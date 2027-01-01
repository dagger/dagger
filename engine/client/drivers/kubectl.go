package drivers

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/traceexec"
)

// kubectlImageDriver starts an engine from an image, image+kubectl://IMAGE,
// as a pod in a Kubernetes cluster, then connects to it with the kube-pod
// driver.
var kubectlImageDriver = kubectl{kubePodDriver}

type kubectl struct {
	Driver
}

// imageTarget is what the kubectl driver reads from an image+kubectl URL.
type imageTarget struct {
	// Ref is the image to run.
	Ref string
	// Version identifies the engine version that Ref runs: its tag, or a
	// prefix of its digest.
	Version string
	// Name is the name of the pod to run it in, or "" to derive one from the
	// version and the pod's spec.
	Name string
	// Cleanup is whether to remove engines left over from other versions.
	Cleanup bool
	// Env is the KEY=VALUE environment to run the engine with.
	Env []string
}

// parseImageTarget reads an imageTarget from an image-style URL
// (scheme://IMAGE?...) the way the image drivers do, except that the "pod"
// query parameter names the pod.
func parseImageTarget(u *url.URL) (*imageTarget, error) {
	q := u.Query()
	t := &imageTarget{
		Ref:     defaultImageRef(u.Host + u.Path),
		Name:    q.Get("pod"),
		Cleanup: cleanupOldEngines(q),
		Env:     q["env"],
	}
	id, err := resolveImageID(t.Ref)
	if err != nil {
		return nil, err
	}
	t.Version = id
	return t, nil
}

// Kubernetes' recommended labels, on every object that the driver creates.
// Cleanup selects by managed-by, component and version, so that it never
// touches objects that someone else created in the namespace, such as the
// Helm chart's (managed-by: Helm).
const (
	nameLabel      = "app.kubernetes.io/name"
	appName        = "dagger-engine"
	instanceLabel  = "app.kubernetes.io/instance"
	versionLabel   = "app.kubernetes.io/version"
	componentLabel = "app.kubernetes.io/component"
	component      = "engine"
	partOfLabel    = "app.kubernetes.io/part-of"
	partOf         = "dagger"
	managedByLabel = "app.kubernetes.io/managed-by"
	managedBy      = "dagger"
)

// engineSelector selects the objects of the engines that the driver created.
var engineSelector = managedByLabel + "=" + managedBy + "," + componentLabel + "=" + component

// everything that Provision does: get, create, wait for, replace and exec
// into the engine pod, create its ConfigMap and Secret, and delete the
// objects of other engine versions by label
var provisionAccess = []access{
	{"get", "pods"},
	{"list", "pods"},
	{"watch", "pods"},
	{"create", "pods"},
	{"patch", "pods"},
	{"delete", "pods"},
	{"create", "pods/exec"},
	{"get", "configmaps"},
	{"list", "configmaps"},
	{"create", "configmaps"},
	{"patch", "configmaps"},
	{"delete", "configmaps"},
	{"get", "secrets"},
	{"list", "secrets"},
	{"create", "secrets"},
	{"patch", "secrets"},
	{"delete", "secrets"},
}

// Available reports whether the cluster that the URL's kubeconfig, context and
// namespace parameters select is reachable and permits what Provision needs to do.
func (k kubectl) Available(ctx context.Context, u *url.URL) (bool, error) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		return false, nil //nolint:nilerr
	}

	if err := checkAccess(ctx, scopeFromQuery(u.Query()), provisionAccess...); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, &UnavailableError{Reason: "kubectl: " + err.Error()}
	}

	return true, nil
}

// Provision runs the engine image as a pod, reusing an existing engine pod of
// the same name if it is healthy and was created from the same spec, and
// connects to it with the kube-pod driver.
//
// The pod is named after the engine version and a hash of its spec, so that
// jobs which configure the engine differently run on different pods instead
// of replacing each other's.
//
// See parsePodConfig for the URL parameters that configure the pod.
func (k kubectl) Provision(ctx context.Context, u *url.URL, opts *DriverOpts) (Connector, error) {
	image, err := parseImageTarget(u)
	if err != nil {
		return nil, err
	}
	slog := slog.SpanLogger(ctx, InstrumentationLibrary)

	q := u.Query()
	sc := scopeFromQuery(q)

	cfg, err := parsePodConfig(q)
	if err != nil {
		return nil, err
	}

	objs, err := k.engineObjects(sc.Namespace, image, cfg, opts)
	if err != nil {
		return nil, err
	}
	podName := objs.pod.Name

	// Before starting a new engine, so that the old ones release their
	// volumes: a new pod cannot attach a ReadWriteOnce volume that an old pod
	// on another node still holds.
	if image.Cleanup {
		if err := k.deleteOtherVersions(ctx, sc, image.Version); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			slog.Warn("failed to remove engines of other versions", "error", err)
		}
	}

	existing, err := k.getPod(ctx, sc, podName)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		slog.Warn("failed to get pod", "pod", podName, "error", err)
	}

	reuse := false
	if existing != nil {
		reason := unusableReason(existing, objs.pod.Annotations[specHashAnnotation])
		if reason == "" && !podReady(existing) {
			// It may be starting, or restarting after a crash; give it the
			// chance to become ready before replacing it.
			if err := k.waitForPod(ctx, sc, podName); err != nil {
				if errors.Is(err, context.Canceled) {
					return nil, err
				}
				reason = "it did not become ready"
			}
		}
		if reason == "" {
			reuse = true
		} else {
			slog.Info("replacing engine pod", "pod", podName, "reason", reason)
			if err := k.deletePod(ctx, sc, podName); err != nil {
				return nil, fmt.Errorf("failed to delete unusable engine pod %q (%s): %w", podName, reason, err)
			}
		}
	}

	if !reuse {
		if err := k.createEngine(ctx, sc, objs); err != nil {
			return nil, fmt.Errorf("failed to create pod: %w", err)
		}
		if err := k.waitForPod(ctx, sc, podName); err != nil {
			return nil, fmt.Errorf("failed waiting for pod: %w", err)
		}
	}

	// Use the kube-pod driver from here.
	v := &url.URL{
		Scheme:   "kube-pod",
		Host:     podName,
		RawQuery: u.RawQuery,
	}

	return k.Driver.Provision(ctx, v, opts)
}

func (k kubectl) apply(ctx context.Context, sc scope, obj any) error {
	manifest, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("failed to marshal object to manifest: %w", err)
	}
	args := append(sc.args(), "apply", "-f-")
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = bytes.NewReader(manifest)
	return traceexec.Exec(ctx, cmd)
}

// engineObjects are the Kubernetes objects that make up an engine.
type engineObjects struct {
	pod       *corev1.Pod
	secret    *corev1.Secret    // nil if not needed
	configMap *corev1.ConfigMap // nil if not needed
}

func (k kubectl) createEngine(ctx context.Context, sc scope, objs *engineObjects) error {
	if objs.secret != nil {
		if err := k.apply(ctx, sc, objs.secret); err != nil {
			return err
		}
	}
	if objs.configMap != nil {
		if err := k.apply(ctx, sc, objs.configMap); err != nil {
			return err
		}
	}
	return k.apply(ctx, sc, objs.pod)
}

// specHashName stands in for the objects' name while their hash is taken, as
// the name may include the hash.
const specHashName = "dagger-engine"

// cloudTokenKey is the Secret key of the Dagger Cloud token.
const cloudTokenKey = "cloudToken"

// engineObjects returns the objects of the engine that image and cfg
// describe. They are named image.Name, or else after the engine version and
// a hash of what they hold, and labeled for cleanup.
func (k kubectl) engineObjects(namespace string, image *imageTarget, cfg *podConfig, opts *DriverOpts) (*engineObjects, error) {
	objs, err := k.buildEngineObjects(namespace, specHashName, image, cfg, opts)
	if err != nil {
		return nil, err
	}
	hash, err := objs.hash()
	if err != nil {
		return nil, err
	}

	name := cmp.Or(image.Name, containerNamePrefix+image.Version+"-"+hash)
	if objs, err = k.buildEngineObjects(namespace, name, image, cfg, opts); err != nil {
		return nil, err
	}

	labels := map[string]string{
		nameLabel: appName,
		// The Pod, ConfigMap and Secret of one engine share its name.
		instanceLabel:  labelValue(name),
		versionLabel:   labelValue(image.Version),
		componentLabel: component,
		partOfLabel:    partOf,
		managedByLabel: managedBy,
	}
	for _, meta := range []*metav1.ObjectMeta{&objs.pod.ObjectMeta, objs.secretMeta(), objs.configMapMeta()} {
		if meta != nil {
			meta.Labels = labels
		}
	}
	objs.pod.Annotations = map[string]string{specHashAnnotation: hash}
	return objs, nil
}

// hash is a short, stable hash of what makes up the engine: the pod's spec,
// and the contents of its ConfigMap and Secret, except the Dagger Cloud
// token's value.
func (objs *engineObjects) hash() (string, error) {
	var content struct {
		Spec      corev1.PodSpec
		ConfigMap map[string]string `json:",omitempty"`
		Secret    map[string][]byte `json:",omitempty"`
	}
	content.Spec = objs.pod.Spec
	if objs.configMap != nil {
		content.ConfigMap = objs.configMap.Data
	}
	if objs.secret != nil {
		content.Secret = maps.Clone(objs.secret.Data)
		// Its presence is in the spec already.
		delete(content.Secret, cloudTokenKey)
	}
	return specHash(content)
}

func (objs *engineObjects) secretMeta() *metav1.ObjectMeta {
	if objs.secret == nil {
		return nil
	}
	return &objs.secret.ObjectMeta
}

func (objs *engineObjects) configMapMeta() *metav1.ObjectMeta {
	if objs.configMap == nil {
		return nil
	}
	return &objs.configMap.ObjectMeta
}

// labelValue returns v if it is a valid label value, or else a hash of it.
// Image tags allow more than label values do: up to 128 characters, starting
// with "_".
func labelValue(v string) string {
	if len(validation.IsValidLabelValue(v)) == 0 {
		return v
	}
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:8])
}

func (k kubectl) buildEngineObjects(namespace, podName string, image *imageTarget, cfg *podConfig, opts *DriverOpts) (*engineObjects, error) {
	var envVars []corev1.EnvVar
	for _, env := range image.Env {
		if name, value, ok := strings.Cut(env, "="); ok {
			envVars = append(envVars, corev1.EnvVar{Name: name, Value: value})
		}
	}

	volume := corev1.Volume{
		Name:         "dagger",
		VolumeSource: cfg.Volume,
	}
	volumes := []corev1.Volume{volume}
	container := corev1.Container{
		Name:  "dagger-engine",
		Image: image.Ref,
		Args:  []string{"--debug"},
		SecurityContext: &corev1.SecurityContext{
			Privileged: new(true),
		},
		Env:          append(slices.Clone(downwardEnv), envVars...),
		Resources:    cfg.resources(opts.GPUSupport != ""),
		VolumeMounts: []corev1.VolumeMount{stateVolumeMount(volume)},
		// Same as the Helm chart's default probes.
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:        engineProbeHandler,
			InitialDelaySeconds: 5,
			TimeoutSeconds:      14,
			PeriodSeconds:       15,
			SuccessThreshold:    1,
			FailureThreshold:    10,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler:                  engineProbeHandler,
			InitialDelaySeconds:           5,
			TimeoutSeconds:                29,
			PeriodSeconds:                 30,
			SuccessThreshold:              1,
			FailureThreshold:              20,
			TerminationGracePeriodSeconds: new(int64(30)),
		},
	}

	objs := &engineObjects{}

	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Secret",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
		},
		Data: map[string][]byte{},
	}

	// Add DAGGER_CLOUD_TOKEN if present in opts
	if opts.DaggerCloudToken != "" {
		secret.Data[cloudTokenKey] = []byte(opts.DaggerCloudToken)
		container.Env = append(container.Env, corev1.EnvVar{
			Name: EnvDaggerCloudToken,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: secret.GetName(),
					},
					Key: cloudTokenKey,
				},
			},
		})
	}

	if _, err := os.Stat(engineCertificatesPath); err == nil {
		i := 0
		if err := filepath.WalkDir(engineCertificatesPath, func(path string, de fs.DirEntry, err error) error {
			if de.IsDir() || err != nil {
				return err
			}

			rel, err := filepath.Rel(engineCertificatesPath, path)
			if err != nil {
				return err
			}
			// rel names a file in a Linux container, whatever OS this is.
			rel = filepath.ToSlash(rel)

			engineCertificateBytes, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			// Secret keys cannot contain "/". This workaround allows
			// conflicts if ~/.config/dagger/ca-certificates has e.g.
			// foo___bar.crt and foo/bar.crt, but I don't see another option.
			key := strings.ReplaceAll(rel, "/", "___")
			secret.Data[key] = engineCertificateBytes
			// When mounting a Secret to a directory, Kubernetes doesn't mount it directly.
			// Instead, it creates a versioned directory and uses symlinks. Dagger does not
			// follow these symlinks when copying these certs into containers that it runs.
			// To avoid the symlinks, we mount each file as its own volume.
			engineCertificateVolume := corev1.Volume{
				Name: fmt.Sprintf("certificate-%d", i),
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: secret.GetName(),
						Items: []corev1.KeyToPath{
							{
								Key:  key,
								Path: rel,
							},
						},
					},
				},
			}
			volumes = append(volumes, engineCertificateVolume)
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
				Name:      engineCertificateVolume.Name,
				ReadOnly:  true,
				SubPath:   rel,
				MountPath: distconsts.EngineCustomCACertsDir + "/" + rel,
			})

			i++
			return nil
		}); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("could not stat certificates", "path", engineCertificatesPath, "error", err)
	}

	if len(secret.Data) > 0 {
		objs.secret = secret
	}

	if _, err := os.Stat(engineConfigPath); err == nil {
		engineConfigBytes, err := os.ReadFile(engineConfigPath)
		if err != nil {
			return nil, err
		}
		base := filepath.Base(config.DefaultConfigPath())
		objs.configMap = &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "v1",
				Kind:       "ConfigMap",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: namespace,
			},
			Data: map[string]string{
				base: string(engineConfigBytes),
			},
		}
		configVolume := corev1.Volume{
			Name: "config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: objs.configMap.GetName(),
					},
				},
			},
		}
		volumes = append(volumes, configVolume)
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      configVolume.Name,
			ReadOnly:  true,
			SubPath:   base,
			MountPath: config.DefaultConfigPath(),
		})
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("could not stat config", "path", engineConfigPath, "error", err)
	}

	spec := corev1.PodSpec{
		Containers: []corev1.Container{container},
		Volumes:    volumes,
		// Restart the engine in place if it crashes or is OOMKilled, keeping
		// its emptyDir state.
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	objs.pod = &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
		},
		Spec: spec,
	}

	return objs, nil
}

// engineProbeHandler checks the engine's health with the dagger CLI that the
// engine image bundles.
var engineProbeHandler = corev1.ProbeHandler{
	Exec: &corev1.ExecAction{
		Command: []string{"sh", "-exc", "dagger core version"},
	},
}

// podReadyTimeout bounds how long Provision waits for an engine pod to pull its
// image and start. kubectl wait's own default, 30s, is shorter than a first
// pull of the engine image (~640MB) often takes.
const podReadyTimeout = "5m"

func (k kubectl) waitForPod(ctx context.Context, sc scope, podName string) error {
	args := append(sc.args(), "wait", "--for=condition=ready", "pod", podName, "--timeout="+podReadyTimeout)
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	return traceexec.Exec(ctx, cmd)
}

func (k kubectl) deletePod(ctx context.Context, sc scope, podName string) error {
	args := append(sc.args(), "delete", "pod", podName, "--ignore-not-found", "--wait")
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	return traceexec.Exec(ctx, cmd)
}

// getPod returns the pod named podName, or nil if there is none.
func (k kubectl) getPod(ctx context.Context, sc scope, podName string) (*corev1.Pod, error) {
	args := append(sc.args(), "get", "pod", podName, "--ignore-not-found", "-o", "json")
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	stdout, _, err := traceexec.ExecOutput(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod: %w", err)
	}
	if strings.TrimSpace(stdout) == "" {
		return nil, nil
	}
	var pod corev1.Pod
	if err := json.Unmarshal([]byte(stdout), &pod); err != nil {
		return nil, fmt.Errorf("failed to decode pod: %w", err)
	}
	return &pod, nil
}

// deleteOtherVersions deletes the objects of the engines that the driver
// created for versions other than version. Engines of the same version with
// another spec are left alone, as another job may be using them.
func (k kubectl) deleteOtherVersions(ctx context.Context, sc scope, version string) error {
	selector := engineSelector + "," + versionLabel + "!=" + labelValue(version)
	args := append(sc.args(), "delete", "pod,configmap,secret", "-l", selector, "--ignore-not-found", "--wait")
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	return traceexec.Exec(ctx, cmd)
}
