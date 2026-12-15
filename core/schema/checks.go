package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type checksSchema struct{}

// First API version with collection reporting metadata. Keep this boundary
// fixed once released so older callers retain their original schema.
const checkCollectionMetadataVersion = "v1.0.0-beta.26"

func (s checksSchema) Install(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass[*core.Check](srv).View(AfterVersion("v1.0.0-0")))
	run := keptFromContent(dagql.NodeFuncWithDynamicInputs("__run", s.run, s.cachePolicy), checkFromContent)
	// The check's own span, which sync starts, is the one frontends show, so
	// a call of __run shows none of its own. It is cached, so it still reports
	// its cache decision, on a span no view shows (CallRequest.NoTelemetry):
	// the remote cache learns what a check ran from it.
	run.Spec.NoTelemetry = true
	dagql.Fields[*core.Check]{
		keptFromContent(dagql.NodeFunc("__withAddress", func(_ context.Context, check dagql.ObjectResult[*core.Check], args struct {
			Address          string
			CollectionItem   bool   `default:"false"`
			GeneratorAddress string `default:""`
		}) (*core.Check, error) {
			copy := check.Self().Clone()
			copy.Address = args.Address
			// Keep the artifact's identity separate from the cached check body.
			copy.CollectionItem = args.CollectionItem
			copy.StaleGenerator = args.GeneratorAddress
			if copy.Unaddressed.Self() == nil {
				copy.Unaddressed = check
			}
			return copy, nil
		}).View(AllVersion).Args(
			dagql.Arg("collectionItem").View(AfterVersion(checkCollectionMetadataVersion)),
			dagql.Arg("generatorAddress").View(AfterVersion(core.GeneratorProjectionVersion)),
		), checkFromContent),
		dagql.NodeFunc("sync", s.sync).DoNotCache("Report each check execution request.").Doc("Run the check and retain its result."),
		run,
		dagql.NodeFunc("__reads", s.reads).Doc("What the check reads, as a directory of files of its workspace, where that is known apart from the check's identity: two checks of a workspace before and after a change with the same one are the same check. Null for every check but an SDK's staleness check, and for that one where it can't be said. It does not hold for a workspace given by a Git URL, whose Git metadata generation can read: don't ask there."),
		dagql.NodeFunc("pass", s.pass).DoNotCache("Read the current check result.").Doc("Run the check and return whether it passes."),
		dagql.NodeFunc("error", s.error).DoNotCache("Read the current check result.").Doc("Run the check and return its failure, if any."),
	}.Install(srv)
}

// reads is what the check reads, where that is known apart from its identity.
// It runs nothing of the check. A failure to tell is logged and answered with
// null, as the check can be compared without it.
func (s checksSchema) reads(ctx context.Context, check dagql.ObjectResult[*core.Check], _ struct{}) (dagql.Nullable[dagql.ObjectResult[*core.Directory]], error) {
	unknown := dagql.Null[dagql.ObjectResult[*core.Directory]]()
	sdk, ok := generatedSDK(check.Self())
	if !ok {
		return unknown, nil
	}
	dir, known, err := (&workspaceSchema{}).sdkGenerationSources(ctx, sdk.Workspace, sdk.Name)
	switch {
	case err != nil && ctx.Err() != nil:
		return unknown, err
	case err != nil:
		slog.WarnContext(ctx, "could not tell what a check reads", "check", check.Self().Address, "error", err)
		return unknown, nil
	case !known:
		return unknown, nil
	}
	return dagql.NonNull(dir), nil
}

// generatedSDK is the SDK whose generated files the check says are up to date,
// if that is what it checks.
func generatedSDK(check *core.Check) (*core.WorkspaceSDK, bool) {
	generator := check.Generator.Self()
	if generator == nil || generator.Function != "generate" || generator.Receiver == nil {
		return nil, false
	}
	return dagql.UnwrapAs[*core.WorkspaceSDK](generator.Receiver)
}

func (s checksSchema) cachePolicy(ctx context.Context, check dagql.ObjectResult[*core.Check], _ struct{}, req *dagql.CallRequest) error {
	req.TTL = check.Self().CacheTTL
	req.DoNotCache = check.Self().Completed
	if check.Self().Completed {
		return nil
	}
	// The check object carries its function's cache policy. Remote checks
	// and generator stale checks report fresh state on every run, as does a
	// rerun of a cached failure.
	rerun, _ := ctx.Value(checkRerunKey{}).(bool)
	if !rerun && check.Self().RemoteArtifact.Self() == nil && check.Self().Generator.Self() == nil {
		return nil
	}
	input := dagql.PerCallInput
	value, err := input.Resolver(ctx, nil)
	if err != nil {
		return err
	}
	return req.SetImplicitInput(ctx, input.Name, value)
}
func (s checksSchema) sync(ctx context.Context, check dagql.ObjectResult[*core.Check], _ struct{}) (dagql.ObjectResult[*core.Check], error) {
	if check.Self().Completed {
		return check, nil
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Check]{}, err
	}
	var failure error
	if check.Self().RemoteArtifact.Self() == nil {
		name := check.Self().Address
		if name == "" {
			name = check.Self().Function
		}
		if name == "" {
			name = "generator stale"
		}
		var span trace.Span
		ctx, span = core.Tracer(ctx).Start(ctx, dagaddress.SpanLabel(name), trace.WithAttributes(
			attribute.Bool(telemetry.UIRollUpLogsAttr, true),
			attribute.Bool(telemetry.UIRollUpSpansAttr, true),
			attribute.String(telemetry.CheckNameAttr, name),
			attribute.Bool(telemetryattrs.CheckCollectionItemAttr, check.Self().CollectionItem),
		))
		defer func() {
			span.SetAttributes(attribute.Bool(telemetry.CheckPassedAttr, failure == nil))
			telemetry.EndWithCause(span, &failure)
		}()
	}
	var result dagql.ObjectResult[*core.Check]
	target := check
	if check.Self().Unaddressed.Self() != nil {
		target = check.Self().Unaddressed
	}
	if failure = srv.Select(ctx, target, &result, dagql.Selector{Field: "__run"}); failure != nil {
		return result, failure
	}
	if result.HitCache() && !result.Self().Passed {
		// A failure is never reused, as for a failed call: run the check
		// again. Requests that joined the failed run while it ran share it.
		if failure = srv.Select(context.WithValue(ctx, checkRerunKey{}, true), target, &result, dagql.Selector{Field: "__run"}); failure != nil {
			return result, failure
		}
	}
	result.Self().ReportResult(ctx, result.HitCache(), check.Self().StaleGenerator)
	if result.Self().Error.Valid {
		failure = result.Self().Error.Value.Self()
	}
	return result, nil
}

// checkFromContent reports whether a check runs in a workspace identified by
// its content and is planned the same way in a later session (see
// keptFromContent): not one whose function is cached per call or session. A
// generator's check reports the generator's state on every run, so it is
// never kept.
func checkFromContent(check dagql.ObjectResult[*core.Check]) bool {
	planned, err := check.ResultCall()
	return err == nil && !planned.SessionBound() &&
		workspaceFromContent(check.Self().Workspace) && check.Self().Generator.Self() == nil
}

func (s checksSchema) run(ctx context.Context, check dagql.ObjectResult[*core.Check], _ struct{}) (dagql.ObjectResult[*core.Check], error) {
	// Only this check is rerun, not the checks its body runs.
	result, err := check.Self().Run(context.WithValue(ctx, checkRerunKey{}, false))
	if err != nil {
		return dagql.ObjectResult[*core.Check]{}, err
	}
	// A failed check runs again in every other session, even one open at
	// the same time. In this one, requests that joined the run share it, and
	// a later request runs it again (see sync). A run that is never reused
	// isn't kept either.
	if !result.Passed {
		dagql.BindToSession(ctx)
	} else if dagql.CurrentCall(ctx).SessionBound() {
		dagql.DeclinePersistence(ctx)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Check]{}, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, result)
}

// checkRerunKey marks a sync's request to run a check again after its
// cached run failed, so the run gets a fresh cache key.
type checkRerunKey struct{}

func (s checksSchema) result(ctx context.Context, check dagql.ObjectResult[*core.Check]) (*core.Check, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	var result dagql.ObjectResult[*core.Check]
	if err := srv.Select(ctx, check, &result, dagql.Selector{Field: "sync"}); err != nil {
		return nil, err
	}
	return result.Self(), nil
}
func (s checksSchema) pass(ctx context.Context, check dagql.ObjectResult[*core.Check], _ struct{}) (bool, error) {
	result, err := s.result(ctx, check)
	if err != nil {
		return false, err
	}
	return result.Passed, nil
}
func (s checksSchema) error(ctx context.Context, check dagql.ObjectResult[*core.Check], _ struct{}) (dagql.Nullable[dagql.ObjectResult[*core.Error]], error) {
	result, err := s.result(ctx, check)
	if err != nil {
		return dagql.Null[dagql.ObjectResult[*core.Error]](), err
	}
	return result.Error, nil
}
