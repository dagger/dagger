package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql"
)

// This closed inventory describes already captured metadata effects. No
// arguments are interpreted, and no operation or recipe is reconstructed.
func containerPartDelegation(v dagql.PersistedPayloadVisit, p persistedContainerPayload, demand dagql.PartKey) (*dagql.PartDelegation, error) {
	if len(p.LazyJSON) != 0 || !p.Metadata.Consumed || demand == ContainerPartMetadata {
		return nil, nil
	}
	if !containerDelegatingCall(v.Call) {
		return nil, nil
	}
	if v.Call.Type == nil || v.Call.Type.NamedType != "Container" || v.Call.Type.Elem != nil {
		return nil, fmt.Errorf("Container delegation: invalid result type")
	}
	if v.Call.Receiver == nil || v.Call.Receiver.ResultID == 0 || v.Call.Receiver.Call != nil {
		return nil, fmt.Errorf("Container delegation: missing exact receiver")
	}
	outputs, err := mapContainerTransferParts(v, p)
	if err != nil {
		return nil, err
	}
	for _, output := range outputs {
		if output.Address.Part == demand {
			if output.State == containerPartAbsent {
				return nil, nil
			}
			return &dagql.PartDelegation{ParentResultID: v.Call.Receiver.ResultID, Address: dagql.PersistedPartAddress{Part: demand}}, nil
		}
	}
	return nil, fmt.Errorf("Container delegation: undeclared part %q", demand)
}

// containerDelegatingCall reports whether call is one of the metadata
// effects whose Container's parts, but its metadata, are each its receiver's
// part of the same key, unchanged, or absent (containerPartDelegation).
func containerDelegatingCall(call *dagql.ResultCall) bool {
	if call == nil {
		return false
	}
	if containerKeepsEveryPart(call) {
		return true
	}
	switch call.Field {
	case "withMountedCache", "withoutMount":
		return call.Kind == dagql.ResultCallKindField && call.Module == nil && call.Nth == 0
	}
	return false
}

// containerKeepsEveryPart reports whether call is one of the metadata
// effects whose Container keeps every part of its receiver unchanged but its
// metadata: those of containerDelegatingCall that leave the mount list as it
// was. A withoutMount drops a mount, and a withMountedCache covers any mount
// at its target with a cache, which has no part.
func containerKeepsEveryPart(call *dagql.ResultCall) bool {
	if call == nil {
		return false
	}
	switch call.Field {
	case "withWorkdir", "withEnvVariable", "withoutDefaultArgs", "__withSystemEnvVariable", "withEntrypoint", "withUnixSocket", "withoutUnixSocket", "withoutEnvVariable":
	default:
		return false
	}
	return call.Kind == dagql.ResultCallKindField && call.Module == nil && call.Nth == 0
}

// DelegatedParts is, by a Container's call alone, the receiver whose parts it
// holds, each one unchanged but its metadata, its own: the calls
// containerDelegatingCall names, made on an exact receiver. every says that it
// holds all of them, as the calls containerKeepsEveryPart names do.
func (family foreignFamilyCodec) DelegatedParts(call *dagql.ResultCall) (receiver uint64, own []dagql.PartKey, every, ok bool) {
	if family != "Container" || !containerDelegatingCall(call) {
		return 0, nil, false, false
	}
	if call.Type == nil || call.Type.NamedType != "Container" || call.Type.Elem != nil {
		return 0, nil, false, false
	}
	if call.Receiver == nil || call.Receiver.ResultID == 0 || call.Receiver.Call != nil {
		return 0, nil, false, false
	}
	return call.Receiver.ResultID, []dagql.PartKey{ContainerPartMetadata}, containerKeepsEveryPart(call), true
}

// RouteParts describes the saved operation without resolving references or
// constructing an operational lazy state. Mount keys are always target paths.
func (family foreignFamilyCodec) RouteParts(v dagql.PersistedPayloadVisit, demand dagql.PartKey) (dagql.LazyOperationRoute, error) {
	router, err := family.newPartRouter(v)
	if err != nil {
		return dagql.LazyOperationRoute{Group: dagql.LazyGroupAddress{OutputPath: slices.Clone(v.Path)}}, err
	}
	return router.route(demand, true)
}

// RouteEachPart routes parts of one payload with one router, so the payload
// is decoded once: each route and error is what RouteParts gives for it,
// without its write set, whose enumeration would read every part of the
// payload for each part routed.
func (family foreignFamilyCodec) RouteEachPart(v dagql.PersistedPayloadVisit, parts []dagql.PartKey) ([]dagql.LazyOperationRoute, []error) {
	routes, errs := make([]dagql.LazyOperationRoute, len(parts)), make([]error, len(parts))
	router, err := family.newPartRouter(v)
	for i, part := range parts {
		if err != nil {
			routes[i], errs[i] = dagql.LazyOperationRoute{Group: dagql.LazyGroupAddress{OutputPath: slices.Clone(v.Path)}}, err
			continue
		}
		routes[i], errs[i] = router.route(part, false)
	}
	return routes, errs
}

// partRouter routes demands on one decoded payload. A probe routes every
// output of its payload, so the payload is decoded once, and the Container
// routing metadata and each part's groups are derived once, not per demand.
// Every derived value is a pure function of the payload, so a route is the
// same whether or not other demands were routed before it.
type partRouter struct {
	family  foreignFamilyCodec
	v       dagql.PersistedPayloadVisit
	payload *partPayload

	routing *containerRouting
	recipe  *containerRecipeDecode
	groups  map[dagql.PartKey]containerPartGroups
	// writeSetErr is the first error mapping any part to its groups, in part
	// order: the error a write-set enumeration returns.
	writeSetErr     error
	writeSetChecked bool
}

type containerRouting struct {
	ctr   *Container
	parts []dagql.PartKey
	err   error
}

type containerRecipeDecode struct {
	route containerRecipeRoute
	err   error
}

type containerPartGroups struct {
	groups []dagql.LazyGroupKey
	err    error
}

func (family foreignFamilyCodec) newPartRouter(v dagql.PersistedPayloadVisit) (*partRouter, error) {
	payload := &partPayload{}
	var err error
	switch family {
	case "Directory":
		err = json.Unmarshal(v.Payload, &payload.directory)
	case "File":
		err = json.Unmarshal(v.Payload, &payload.file)
	case "Container":
		err = json.Unmarshal(v.Payload, &payload.container)
	default:
		err = fmt.Errorf("no part operation for %s", family)
	}
	if err != nil {
		return nil, err
	}
	return &partRouter{family: family, v: v, payload: payload}, nil
}

// route routes demand. Without withWriteSet the route's write set is left
// empty, but every error enumerating it is still returned.
func (router *partRouter) route(demand dagql.PartKey, withWriteSet bool) (dagql.LazyOperationRoute, error) {
	v := router.v
	route := dagql.LazyOperationRoute{Group: dagql.LazyGroupAddress{OutputPath: slices.Clone(v.Path)}}
	add := func(part dagql.PartKey) {
		if withWriteSet {
			route.WriteSet = append(route.WriteSet, dagql.PersistedPartAddress{OutputPath: slices.Clone(v.Path), Part: part})
		}
	}
	switch router.family {
	case "Directory":
		p := &router.payload.directory
		if p.LazyKind == "" {
			return route, nil
		}
		if _, ok := persistedDirectoryLazyVisitors[p.LazyKind]; !ok {
			return route, fmt.Errorf("unknown Directory operation %q", p.LazyKind)
		}
		if demand != "snapshot" {
			return route, fmt.Errorf("unknown Directory part %q", demand)
		}
		route.HasLazyOperation = true
		route.Group.Group = dagql.LazyGroupWhole
		add("snapshot")
	case "File":
		p := &router.payload.file
		if p.LazyKind == "" {
			return route, nil
		}
		if _, ok := persistedFileLazyVisitors[p.LazyKind]; !ok {
			return route, fmt.Errorf("unknown File operation %q", p.LazyKind)
		}
		if demand != "snapshot" {
			return route, fmt.Errorf("unknown File part %q", demand)
		}
		route.HasLazyOperation = true
		route.Group.Group = dagql.LazyGroupWhole
		add("snapshot")
	case "Container":
		p := &router.payload.container
		if len(p.LazyJSON) == 0 && router.payload.containerRoute == nil {
			delegation, err := containerPartDelegation(v, *p, demand)
			route.Delegation = delegation
			return route, err
		}
		if v.Call == nil {
			return route, fmt.Errorf("Container lazy: missing recorded call")
		}
		field := v.Call.Field
		if _, ok := persistedContainerRecipeVisitors[field]; !ok {
			return route, fmt.Errorf("unknown Container operation %q", field)
		}
		route.HasLazyOperation = true
		routing := router.containerRouting()
		if routing.err != nil {
			return route, routing.err
		}
		if field == "import" {
			route.Group.Group = dagql.LazyGroupWhole
			for _, part := range routing.parts {
				add(part)
			}
			return route, nil
		}
		if demand != ContainerPartMetadata && !p.Metadata.Consumed {
			route.NeedsMetadata = true
			route.Copies = router.copiesBeforeMetadata(field, demand)
			return route, nil
		}
		demanded := router.partGroups(demand)
		if demanded.err != nil {
			return route, demanded.err
		}
		if len(demanded.groups) != 1 {
			return route, fmt.Errorf("Container lazy: part maps to %d groups", len(demanded.groups))
		}
		route.Group.Group = demanded.groups[0]
		recipe, err := router.containerRecipeRoute()
		if err != nil {
			return route, err
		}
		route.Copies = !containerGroupRunsStep(containerRecipeWritesSnapshots(field, recipe), route.Group.Group)
		if demand == ContainerPartMetadata {
			add(demand)
			return route, nil
		}
		if !withWriteSet {
			return route, router.writeSetError()
		}
		for _, part := range routing.parts {
			mapped := router.partGroups(part)
			if mapped.err != nil {
				return route, mapped.err
			}
			if slices.Contains(mapped.groups, route.Group.Group) {
				add(part)
			}
		}
	default:
		return route, fmt.Errorf("no part operation for %s", router.family)
	}
	return route, nil
}

// containerRouting returns the Container's routing metadata and its parts,
// metadata first.
func (router *partRouter) containerRouting() *containerRouting {
	if router.routing == nil {
		routing := &containerRouting{}
		routing.ctr, routing.err = containerRoutingMetadata(router.payload.container.Metadata.Value)
		if routing.err == nil {
			routing.parts = append([]dagql.PartKey{ContainerPartMetadata}, containerSnapshotParts(routing.ctr)...)
		}
		router.routing = routing
	}
	return router.routing
}

// containerRecipeRoute returns what routing reads from the Container's
// recipe: the live recipe's, or its recorded JSON decoded once.
func (router *partRouter) containerRecipeRoute() (containerRecipeRoute, error) {
	if route := router.payload.containerRoute; route != nil {
		return *route, nil
	}
	if router.recipe == nil {
		decoded := &containerRecipeDecode{}
		decoded.route, decoded.err = decodeContainerRecipeRoute(router.v.Call.Field, router.payload.container.LazyJSON)
		router.recipe = decoded
	}
	return router.recipe.route, router.recipe.err
}

// partGroups returns the groups part maps to under the Container's recorded
// operation. The returned groups are shared and must not be modified.
func (router *partRouter) partGroups(part dagql.PartKey) containerPartGroups {
	if mapped, ok := router.groups[part]; ok {
		return mapped
	}
	if router.groups == nil {
		router.groups = make(map[dagql.PartKey]containerPartGroups)
	}
	var mapped containerPartGroups
	if route, err := router.containerRecipeRoute(); err != nil {
		mapped.err = err
	} else {
		mapped.groups, mapped.err = containerRecipeGroups(router.v.Call.Field, route, router.containerRouting().ctr, []dagql.PartKey{part})
	}
	router.groups[part] = mapped
	return mapped
}

// copiesBeforeMetadata reports whether field's step only copies part, in a
// record whose metadata hasn't run. Such a record holds the parent's mounts,
// which the step hasn't changed yet. A cache may only ever get this record of
// the container, and it learns from it which parts the step makes.
func (router *partRouter) copiesBeforeMetadata(field string, part dagql.PartKey) bool {
	mapped := router.partGroups(part)
	if mapped.err != nil || len(mapped.groups) != 1 {
		return false
	}
	recipe, err := router.containerRecipeRoute()
	return err == nil && !containerGroupRunsStep(containerRecipeWritesSnapshots(field, recipe), mapped.groups[0])
}

// writeSetError returns the first error mapping a Container part to its
// groups, in part order: what enumerating any demand's write set returns.
func (router *partRouter) writeSetError() error {
	if !router.writeSetChecked {
		for _, part := range router.containerRouting().parts {
			if mapped := router.partGroups(part); mapped.err != nil {
				router.writeSetErr = mapped.err
				break
			}
		}
		router.writeSetChecked = true
	}
	return router.writeSetErr
}

// Only scalar topology is materialized; handles and services remain encoded.
func containerRoutingMetadata(p persistedContainerMetadataValue) (*Container, error) {
	ctr := &Container{Config: p.Config, Platform: p.Platform}
	for _, m := range p.Mounts {
		mount := ContainerMount{Target: m.Target, Readonly: m.Readonly, ObservedSource: m.ObservedSource}
		switch m.Kind {
		case persistedContainerMountKindDirectory:
			mount.DirectorySource = new(LazyAccessor[*Directory, *Container])
		case persistedContainerMountKindFile:
			mount.FileSource = new(LazyAccessor[*File, *Container])
		case persistedContainerMountKindCache:
			mount.CacheSource = new(CacheMountSource)
		case persistedContainerMountKindVolume:
			mount.VolumeSource = new(VolumeMountSource)
		case persistedContainerMountKindFiles:
			mount.FilesSource = new(FilesMountSource)
		case persistedContainerMountKindTmpfs:
			mount.TmpfsSource = new(TmpfsMountSource)
		default:
			return nil, fmt.Errorf("unknown mount kind %q", m.Kind)
		}
		ctr.Mounts = append(ctr.Mounts, mount)
	}
	return ctr, nil
}

// containerRecipeRoute is what routing reads from a Container's recipe, for
// the field that recorded it.
type containerRecipeRoute struct {
	// volatileCacheHit is a withExec recipe that replays a volatile exec's
	// cache hit.
	volatileCacheHit bool
	// target is a mount's target.
	target string
	// path is the path a recipe writes.
	path string
}

// decodeContainerRecipeRoute decodes what routing reads from a recipe's JSON.
func decodeContainerRecipeRoute(field string, raw json.RawMessage) (containerRecipeRoute, error) {
	var route containerRecipeRoute
	switch field {
	case "withExec":
		var p persistedContainerExecLazy
		if err := json.Unmarshal(raw, &p); err != nil {
			return route, err
		}
		route.volatileCacheHit = p.VolatileCacheHitParentResultID != 0
	case "withMountedDirectory", "withMountedObservedDirectory", "withMountedFile", "__withMountedPathDockerfileCompat":
		var p struct {
			Target string `json:"target"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return route, err
		}
		route.target = p.Target
	case "withDirectory", "withFile", "withNewFile", "withoutDirectory", "withoutFile", "withoutFiles":
		var p struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return route, err
		}
		route.path = p.Path
	case "withSymlink":
		var p persistedContainerWithSymlinkLazy
		if err := json.Unmarshal(raw, &p); err != nil {
			return route, err
		}
		route.path = p.LinkPath
	}
	return route, nil
}

// containerRecipeWritesSnapshots reports whether the recorded operation's step
// writes snapshot parts (containerSnapshotWriter): it is one of the fields
// containerRecipeGroups doesn't map as a change of metadata alone.
func containerRecipeWritesSnapshots(field string, route containerRecipeRoute) bool {
	switch field {
	case "withExec":
		return !route.volatileCacheHit
	case "from", "withRootfs",
		"withMountedDirectory", "withMountedFile", "__withMountedPathDockerfileCompat",
		"withDirectory", "withFile", "withNewFile", "withoutDirectory", "withoutFile", "withoutFiles", "withSymlink":
		return true
	default:
		return false
	}
}

func containerRecipeGroups(field string, route containerRecipeRoute, ctr *Container, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error) {
	// These existing mapping helpers are pure and require no lazy latch or inputs.
	switch field {
	case "withExec":
		if route.volatileCacheHit {
			return templateAContainerGroups(ctr, parts)
		}
		return (&ContainerExecLazy{}).ContainerLazyGroups(context.Background(), ctr, parts)
	case "from", "withRootfs":
		return (&ContainerFromImageRefLazy{}).ContainerLazyGroups(context.Background(), ctr, parts)
	case "withMountedDirectory", "withMountedObservedDirectory", "withMountedFile", "__withMountedPathDockerfileCompat":
		return containerMountWriterGroups(ctr, route.target, parts)
	case "withDirectory", "withFile", "withNewFile", "withoutDirectory", "withoutFile", "withoutFiles", "withSymlink":
		return containerPathWriterGroups(ctr, []string{route.path}, parts)
	default:
		return templateAContainerGroups(ctr, parts)
	}
}
