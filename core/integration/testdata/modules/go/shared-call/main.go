package main

import (
	"context"
	"crypto/rand"
	"fmt"
)

type Test struct{}

// Fn records that its run started, waits for the barrier to open, records
// that its run ended, and returns its run's name. Each run of Fn has a name of
// its own, so the lines in the volume count the runs.
func (*Test) Fn(ctx context.Context, volume, image string) (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	run := fmt.Sprintf("%x", raw)
	_, err := dag.Container().
		From(image).
		WithMountedCache("/c", dag.CacheVolume(volume)).
		WithEnvVariable("RUN", run).
		WithExec([]string{"sh", "-c", `echo $RUN >> /c/starts
for i in $(seq 1200); do [ -e /c/open ] && break; sleep 0.1; done
[ -e /c/open ] || exit 1
echo $RUN >> /c/ends`}).
		Sync(ctx)
	if err != nil {
		return "", err
	}
	return run, nil
}

// Read returns the lines Fn's runs wrote to file in the volume. The module
// namespaces its cache volumes, so only the module's own functions see the
// volume Fn uses. A caller gives each read a nonce of its own, so none is
// answered from the cache.
func (*Test) Read(ctx context.Context, volume, image, file, nonce string) (string, error) {
	return dag.Container().
		From(image).
		WithMountedCache("/c", dag.CacheVolume(volume)).
		WithEnvVariable("NONCE", nonce).
		WithExec([]string{"sh", "-c", "cat /c/" + file + " 2>/dev/null || true"}).
		Stdout(ctx)
}

// Open opens the barrier Fn's runs wait for.
func (*Test) Open(ctx context.Context, volume, image, nonce string) (string, error) {
	return dag.Container().
		From(image).
		WithMountedCache("/c", dag.CacheVolume(volume)).
		WithEnvVariable("NONCE", nonce).
		WithExec([]string{"touch", "/c/open"}).
		Stdout(ctx)
}
