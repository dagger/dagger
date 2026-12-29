package schema

import (
	"context"
	"errors"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

type cacheSchema struct{}

var _ SchemaResolvers = &cacheSchema{}

func (s *cacheSchema) Name() string {
	return "cache"
}

func (s *cacheSchema) Install(srv *dagql.Server) {
	dagql.Fields[*core.Query]{
		dagql.NodeFuncWithDynamicInputs("cacheVolume", s.cacheVolume, s.cacheVolumeCacheKey).FollowsFromInputs().
			IsPersistable().
			Doc("Constructs a cache volume for a given cache key.").
			Args(
				dagql.Arg("key").Doc(`A string identifier to target this cache volume (e.g., "modules-cache").`),
				dagql.Arg("source").Doc(`Identifier of the directory to use as the cache volume's root.`).
					View(AfterVersion("v0.21.0")),
				dagql.Arg("sharing").Doc(`Sharing mode of the cache volume.`).
					View(AfterVersion("v0.21.0")),
				dagql.Arg("owner").Doc(`A user:group to set for the cache volume root.`,
					`The user and group can either be an ID (1000:1000) or a name (foo:bar).`,
					`If the group is omitted, it defaults to the same as the user.`).
					View(AfterVersion("v0.21.0")),
				dagql.Arg("mergeable").Doc(`Whether a file of one copy of this volume may be added to a copy that lacks it.`,
					`When Dagger Cloud starts a check on a new engine, it fills the volume from the copies that earlier runs saved. If this is true and several copies are available, as when a check was split over several engines, the volume gets the files of all of them. A file that several copies have stays as the first copy has it.`,
					`Set it for volumes whose files stand alone: downloads, and caches that store each entry under a hash.`,
					`Do not set it for volumes whose files have to match each other, such as the incremental build state of tsc.`,
					`It is part of the volume's identity, as sharing and owner are: the volume with this set and the volume with the same key without it are two volumes. Adding it to a volume that has been used starts a new, empty volume.`).
					View(AfterVersion("v1.0.0-beta.33")),
			),
	}.Install(srv)

	dagql.Fields[*core.CacheVolume]{}.Install(srv)
}

// sdkEntrypointCacheNamespace is the namespace every module entrypoint on an
// engine shares, so an SDK's build caches stay warm across the modules it
// builds. The engine cannot tell an SDK's generated entrypoint from one a
// module author wrote, so its authors are trusted like the built-in SDK
// runtimes; it is kept apart from their "internal" namespace, so entrypoint
// code cannot reach the volumes every legacy module build mounts.
const sdkEntrypointCacheNamespace = "sdkEntrypoint"

type cacheArgs struct {
	Key       string
	Namespace string `internal:"true" default:""`
	Source    dagql.Optional[core.DirectoryID]
	Sharing   core.CacheSharingMode `default:"SHARED"`
	Owner     string                `default:""`
	Mergeable bool                  `default:"false"`
}

func (s *cacheSchema) cacheVolumeCacheKey(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Query],
	args cacheArgs,
	req *dagql.CallRequest,
) error {
	if args.Namespace == "" {
		if clientMetadata, err := engine.ClientMetadataFromContext(ctx); err == nil && clientMetadata.SDKEntrypoint {
			return req.SetArgInput(ctx, "namespace", dagql.NewString(sdkEntrypointCacheNamespace), false)
		}
		// The namespace is the module's name and where it is from, which are
		// the module's own and the same at every commit of its code: reading
		// them is no read of the commit.
		m, err := parent.Self().CurrentModule(dagql.WithoutReadState(ctx))
		if err != nil && !errors.Is(err, core.ErrNoCurrentModule) {
			return err
		}
		namespaceKey, err := namespaceFromModule(ctx, m.Self())
		if err != nil {
			return err
		}
		args.Namespace = namespaceKey
		if err := req.SetArgInput(ctx, "namespace", dagql.NewString(namespaceKey), false); err != nil {
			return err
		}
	}

	return nil
}

func (s *cacheSchema) cacheVolume(ctx context.Context, parent dagql.ObjectResult[*core.Query], args cacheArgs) (dagql.Result[*core.CacheVolume], error) {
	source := dagql.Nullable[dagql.ObjectResult[*core.Directory]]{}
	if args.Source.Valid {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return dagql.Result[*core.CacheVolume]{}, err
		}
		loaded, err := args.Source.Value.Load(ctx, srv)
		if err != nil {
			return dagql.Result[*core.CacheVolume]{}, err
		}
		source = dagql.NonNull(loaded)
	}

	cache := core.NewCache(
		args.Key,
		args.Namespace,
		source,
		args.Sharing,
		args.Owner,
	)
	cache.Mergeable = args.Mergeable
	if err := cache.InitializeSnapshot(ctx); err != nil {
		return dagql.Result[*core.CacheVolume]{}, err
	}
	return dagql.NewResultForCurrentCall(ctx, cache)
}

func namespaceFromModule(ctx context.Context, m *core.Module) (string, error) {
	if m == nil {
		return "mainClient", nil
	}

	src := m.Source.Value
	name := src.Self().ModuleOriginalName

	var symbolic string
	switch src.Self().Kind {
	case core.ModuleSourceKindLocal:
		symbolic = src.Self().SourceRootSubpath
	case core.ModuleSourceKindGit:
		symbolic = src.Self().Git.Symbolic
	case core.ModuleSourceKindDir:
		if symbolic = src.Self().OriginSymbolic(); symbolic != "" {
			break
		}
		sourceDigest, err := src.Self().SourceImplementationDigest(ctx)
		if err != nil {
			return "", err
		}
		symbolic = sourceDigest.String()
	}

	return "mod(" + name + symbolic + ")", nil
}
