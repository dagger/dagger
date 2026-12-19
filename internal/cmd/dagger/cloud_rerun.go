package daggercmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/gitref"
	cloudapi "github.com/dagger/dagger/internal/cloud"
)

// cloudLoadCheckName is the internal "load" check that validates a commit: it
// discovers and runs the commit's checks. It re-runs through rerunLoad rather
// than rerunChecks. Mirrors checks.LoadStatusName in the Cloud API.
const cloudLoadCheckName = "load"

// isCloudLoadCheck reports whether c is the internal load check. Match on the
// Internal flag as well as the name so a user-defined check that happens to
// be named "load" (module check names are normally namespaced, but the server
// owns the naming) is never misrouted through rerunLoad.
func isCloudLoadCheck(c cloudapi.Check) bool {
	return c.Internal && c.Name == cloudLoadCheckName
}

// errNoCloudRerunTargets signals the benign "nothing failed" case so the command
// can report it without a non-zero exit.
var errNoCloudRerunTargets = errors.New("no failed checks to re-run")

var (
	cloudRerunChecks     []string
	cloudRerunFailed     bool
	cloudRerunAll        bool
	cloudRerunCommit     string
	cloudRerunPR         string
	cloudRerunCleanSlate bool
	cloudRerunDryRun     bool
)

var cloudRerunCmd = &cobra.Command{
	Use:   "rerun [--check NAME ...] [--failed | --all]",
	Short: "Re-run checks on Dagger Cloud for the current commit",
	Long: `Re-run checks on Dagger Cloud, against the commit CI already ran on.

By default this targets the commit at the current HEAD (matched by SHA, falling
back to the branch or PR it belongs to) and re-runs the checks that failed. Pass
--check to pick specific checks by name, --all to re-run everything, or
--commit/--pr to target a different commit. --commit also accepts the merge
commit CI tested for a pull request.

The repository is the remote workspace selected with -W, or else whichever of
the local checkout's git remotes Cloud has checks for, whatever the remote is
named. Checks are searched in the Cloud orgs you are a member of; pass --org to
search another org.

Only outermost checks can be re-run; sub-checks run as part of their parent
check, so name the parent (e.g. "ci:bootstrap", not "ci:bootstrap:lint").

This re-runs a check that already exists in Cloud for the commit. If CI hasn't
run on the commit yet there's nothing to re-run -- use 'dagger check' to run
checks locally against your working tree.`,
	Args: cobra.NoArgs,
	RunE: cloudCLI.Rerun,
}

func init() {
	cloudRerunCmd.Flags().StringArrayVar(&cloudRerunChecks, "check", nil, "Re-run a check by name or native CI trace ID (repeatable)")
	cloudRerunCmd.Flags().BoolVar(&cloudRerunFailed, "failed", false, "Re-run the failed checks (the default when no --check is given)")
	cloudRerunCmd.Flags().BoolVar(&cloudRerunAll, "all", false, "Re-run every check, including ones that passed")
	cloudRerunCmd.Flags().StringVar(&cloudRerunCommit, "commit", "", "Target a specific commit SHA instead of the current HEAD")
	cloudRerunCmd.Flags().StringVar(&cloudRerunPR, "pr", "", "Target a specific pull request number")
	cloudRerunCmd.Flags().BoolVar(&cloudRerunCleanSlate, "clean-slate", false, "Re-run without reusing cache (experimental; requires an org feature)")
	cloudRerunCmd.Flags().BoolVar(&cloudRerunDryRun, "dry-run", false, "Show which checks would be re-run without triggering anything")
	cloudRerunCmd.Flags().BoolVar(&cloudJSON, "json", false, "Print JSON output")
	cloudRerunCmd.MarkFlagsMutuallyExclusive("check", "failed")
	cloudRerunCmd.MarkFlagsMutuallyExclusive("check", "all")
	cloudRerunCmd.MarkFlagsMutuallyExclusive("failed", "all")
	cloudRerunCmd.MarkFlagsMutuallyExclusive("commit", "pr")
	cloudCheckCmd.AddCommand(cloudRerunCmd)
}

func (cli *CloudCLI) Rerun(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()

	addresses, err := cloudRerunTargetAddresses(ctx)
	if err != nil {
		return err
	}

	// Load every check on the target commit (unfiltered) so a bad --check name
	// can be reported against the real list rather than silently matching none.
	res, selectors, err := cli.loadCloudCheckQueryForWorkspace(ctx, addresses, nil, true)
	if err != nil {
		return err
	}
	if len(res.Rows) == 0 {
		if cloudChecksOrg() == "" {
			return fmt.Errorf("no Cloud checks found for the target commit in the Cloud orgs you are a member of; has CI run on it yet? (pass --org to search another org; use 'dagger check' to run locally)")
		}
		return fmt.Errorf("no Cloud checks found for the target commit in Cloud org %q; has CI run on it yet? (use 'dagger check' to run locally)", cloudChecksOrg())
	}

	commit, _, err := selectCloudCheckCommit(res.Rows, selectors)
	if err != nil {
		renderAmbiguousCloudChecks(cmd, res.Rows)
		return err
	}

	// Re-run candidates come from the commit's full check set (including internal
	// checks like "load"), not the visible-filtered rows, so a failed load check
	// is re-runnable even when it hides public checks.
	targets, err := cloudRerunTargets(commit.Checks)
	if errors.Is(err, errNoCloudRerunTargets) {
		fmt.Fprintln(cmd.OutOrStdout(), "No failed checks to re-run. Use --all to re-run every check, or --check NAME to pick one.")
		return nil
	}
	if err != nil {
		return err
	}

	if cloudRerunDryRun {
		return renderCloudRerunDryRun(cmd, commit, targets)
	}

	queued, skipped, err := cloudRerunTrigger(ctx, res.Client, res.OrgID, targets)
	if err != nil {
		return err
	}

	return renderCloudRerun(cmd, res.OrgName, commit, targets, queued, skipped)
}

// cloudRerunPlan splits targets into the checks that will actually be triggered
// (regular checks batched via rerunChecks, failed load checks via rerunLoad) and
// the ones skipped before triggering, keyed by name with a reason. The only
// pre-skip today is a non-failed load check: the server rejects re-running one,
// and re-running a passing check is meaningless.
func cloudRerunPlan(targets []cloudapi.Check) (checkTargets, loadTargets []cloudapi.Check, skipped map[string]string) {
	skipped = map[string]string{}
	for _, c := range targets {
		if isCloudLoadCheck(c) {
			if cloudResultForStatus(c.Status) == "red" {
				loadTargets = append(loadTargets, c)
			} else {
				skipped[c.Name] = "load check passed; only a failed load check can be re-run"
			}
			continue
		}
		checkTargets = append(checkTargets, c)
	}
	return checkTargets, loadTargets, skipped
}

// cloudRerunTrigger enqueues the re-runs per the plan, routing failed load checks
// through rerunLoad and batching the rest through rerunChecks.
func cloudRerunTrigger(ctx context.Context, client *cloudapi.Client, orgID string, targets []cloudapi.Check) ([]cloudapi.Check, map[string]string, error) {
	checkTargets, loadTargets, skipped := cloudRerunPlan(targets)

	var queued []cloudapi.Check
	if len(checkTargets) > 0 {
		ids := make([]string, len(checkTargets))
		for i, c := range checkTargets {
			ids[i] = c.ID
		}
		q, err := client.RerunChecks(ctx, orgID, ids, cloudRerunCleanSlate)
		if err != nil {
			return nil, nil, fmt.Errorf("re-run checks: %w", err)
		}
		queued = append(queued, q...)
	}
	for _, c := range loadTargets {
		q, err := client.RerunLoad(ctx, orgID, c.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("re-run load check: %w", err)
		}
		if q != nil {
			queued = append(queued, *q)
		}
	}
	return queued, skipped, nil
}

// cloudRerunTargetAddresses resolves the workspace addresses whose commit should
// be re-run. The commit is --commit/--pr, or else the clean local checkout's
// HEAD. The repository is the remote workspace selected with -W, or else every
// remote of the local checkout (honoring a local -W): the repo CI ran on is
// often not origin (e.g. "upstream" in a fork checkout), so the Cloud lookup
// decides which remote has the checks.
func cloudRerunTargetAddresses(ctx context.Context) ([]string, error) {
	version := cloudRerunCommit
	if cloudRerunPR != "" {
		version = "pull/" + cloudRerunPR + "/head"
	}

	address := strings.TrimSpace(workspaceRef)
	remote, ok, err := parseWorkspaceRemoteAddress(ctx, address)
	if err != nil {
		return nil, err
	}
	if ok {
		if version == "" {
			return []string{address}, nil
		}
		return []string{gitref.RefString(remote.CloneRef, remote.Path, version)}, nil
	}

	repoRoot, workspacePath, err := localWorkspaceGitPaths(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("cannot determine the target commit: %w; pass -W with a remote workspace", err)
	}
	if version == "" {
		dirty, err := gitWorktreeDirty(ctx, repoRoot)
		if err != nil {
			return nil, err
		}
		if dirty {
			return nil, fmt.Errorf("cannot determine the target commit: workspace has uncommitted changes; pass --commit or --pr")
		}
		if version, err = currentGitCommit(ctx, repoRoot); err != nil {
			return nil, err
		}
	}
	cloneRefs, err := localGitRemoteCloneRefs(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("cannot determine the target repository: %w; pass -W with a remote workspace", err)
	}
	var addresses []string
	for _, cloneRef := range cloneRefs {
		candidate := gitref.RefString(cloneRef, workspacePath, version)
		// A remote at a local path, or one that isn't a git host address,
		// can't have Cloud checks; leave it out rather than fail the lookup.
		if _, ok, err := parseWorkspaceRemoteAddress(ctx, candidate); err == nil && ok {
			addresses = append(addresses, candidate)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("cannot determine the target repository: no git remote of %s is a remote repository; pass -W with a remote workspace", repoRoot)
	}
	return addresses, nil
}

// cloudRerunTargets picks which of the commit's checks to re-run based on the
// selector flags: explicit --check names, --all, or (the default) the failed
// checks only.
func cloudRerunTargets(attempts []cloudapi.Check) ([]cloudapi.Check, error) {
	checks := latestCloudChecksByName(attempts)
	if len(cloudRerunChecks) > 0 {
		byName := make(map[string]cloudapi.Check, len(checks))
		for _, c := range checks {
			byName[stripDAGScheme(c.Name)] = c
		}
		var targets []cloudapi.Check
		var missing []string
		for _, name := range cloudRerunChecks {
			key := stripDAGScheme(name)
			if _, found := byName[key]; !found && name != "" {
				var registered string
				for _, attempt := range attempts {
					if attempt.TraceID != name {
						continue
					}
					if registered != "" && registered != attempt.Name {
						return nil, fmt.Errorf("trace %s contains multiple Cloud checks; select one by name", name)
					}
					registered = attempt.Name
				}
				if registered != "" {
					key = stripDAGScheme(registered)
				}
			}
			if _, ok := byName[key]; !ok {
				if matches := artifact.MatchTypeKey(slices.Sorted(maps.Keys(byName)), key); len(matches) == 1 {
					key = matches[0]
				}
			}
			if c, ok := byName[key]; ok {
				targets = append(targets, c)
			} else {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("check %s not found for the target commit; available: %s",
				strings.Join(missing, ", "), strings.Join(cloudCheckNames(checks), ", "))
		}
		return targets, nil
	}

	if cloudRerunAll {
		if len(checks) == 0 {
			return nil, fmt.Errorf("no checks found for the target commit")
		}
		return checks, nil
	}

	var failed []cloudapi.Check
	for _, c := range checks {
		if cloudResultForStatus(c.Status) == "red" {
			failed = append(failed, c)
		}
	}
	if len(failed) == 0 {
		return nil, errNoCloudRerunTargets
	}
	return failed, nil
}

// stripDAGScheme returns a check name's dag:// address as the scheme-less name
// Cloud uses, so --check accepts either form. The name is the address path, or
// the check key of a path-less address such as "dag://?check=lint". A
// non-address name is unchanged.
func stripDAGScheme(name string) string {
	if !dagaddress.IsAddress(name) {
		return name
	}
	addr, err := dagaddress.Parse(name)
	if err != nil {
		return name
	}
	if addr.Matrix != "" {
		addr.Types = nil
		addr.Absolute = false
		return strings.TrimPrefix(addr.String(), "dag://#")
	}
	return addr.ArtifactPath("check")
}

func cloudCheckNames(checks []cloudapi.Check) []string {
	names := make([]string, len(checks))
	for i, c := range checks {
		names[i] = c.Name
	}
	return names
}

func renderCloudRerun(cmd *cobra.Command, orgName string, commit cloudapi.CheckCommit, targets, queued []cloudapi.Check, skipped map[string]string) error {
	if cloudJSON {
		return renderCloudRerunJSON(cmd, orgName, queued)
	}

	out := cmd.OutOrStdout()
	enqueued := make(map[string]bool, len(queued))
	for _, c := range queued {
		enqueued[c.Name] = true
	}

	fmt.Fprintf(out, "Re-running %d of %d check(s) on %s:\n", len(queued), len(targets), cloudRerunRefLabel(commit))
	for _, c := range targets {
		switch {
		case enqueued[c.Name]:
			if u := cloudChecksPageURL(orgName, c); u != "" {
				fmt.Fprintf(out, "  %s  %s\n", c.Name, u)
			} else {
				fmt.Fprintf(out, "  %s\n", c.Name)
			}
		case skipped[c.Name] != "":
			fmt.Fprintf(out, "  %s  (skipped: %s)\n", c.Name, skipped[c.Name])
		default:
			// Not enqueued and not pre-skipped: rerunChecks dropped it because it
			// was already running or queued on Cloud.
			fmt.Fprintf(out, "  %s  (skipped; already running)\n", c.Name)
		}
	}
	return nil
}

// renderCloudRerunDryRun reports what a real run would trigger -- which mutation
// each check routes through, and which are skipped and why -- without enqueueing
// anything.
func renderCloudRerunDryRun(cmd *cobra.Command, commit cloudapi.CheckCommit, targets []cloudapi.Check) error {
	_, _, skipped := cloudRerunPlan(targets)
	if cloudJSON {
		type outCheck struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Status  string `json:"status"`
			Via     string `json:"via,omitempty"`
			Skipped string `json:"skipped,omitempty"`
		}
		items := make([]outCheck, 0, len(targets))
		for _, c := range targets {
			oc := outCheck{ID: c.ID, Name: c.Name, Status: c.Status}
			switch {
			case skipped[c.Name] != "":
				oc.Skipped = skipped[c.Name]
			case isCloudLoadCheck(c):
				oc.Via = "rerunLoad"
			default:
				oc.Via = "rerunChecks"
			}
			items = append(items, oc)
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(items)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Would re-run %d of %d check(s) on %s:\n", len(targets)-len(skipped), len(targets), cloudRerunRefLabel(commit))
	for _, c := range targets {
		if reason := skipped[c.Name]; reason != "" {
			fmt.Fprintf(out, "  %s  [%s] skipped: %s\n", c.Name, strings.ToLower(c.Status), reason)
			continue
		}
		via := "rerunChecks"
		if isCloudLoadCheck(c) {
			via = "rerunLoad"
		}
		fmt.Fprintf(out, "  %s  [%s] via %s\n", c.Name, strings.ToLower(c.Status), via)
	}
	return nil
}

func renderCloudRerunJSON(cmd *cobra.Command, orgName string, queued []cloudapi.Check) error {
	type outCheck struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
		URL    string `json:"url,omitempty"`
	}
	items := make([]outCheck, 0, len(queued))
	for _, c := range queued {
		items = append(items, outCheck{
			ID:     c.ID,
			Name:   c.Name,
			Status: c.Status,
			URL:    cloudChecksPageURL(orgName, c),
		})
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(items)
}

// cloudRerunRefLabel describes the commit being re-run, preferring its PR
// reference and falling back to repo@sha.
func cloudRerunRefLabel(commit cloudapi.CheckCommit) string {
	label := normalizeGitHubRepo(commit.Repo) + "@" + shortCloudSHA(commit.CommitSHA)
	for _, ref := range commit.Refs {
		if ref.Typename == "CheckCommitPullRequestRef" {
			return fmt.Sprintf("PR #%d (%s)", ref.Number, label)
		}
	}
	return label
}

// cloudChecksPageURL builds the Dagger Cloud checks page link for a check. It
// mirrors the API's traceURL format verbatim (unescaped PinnedRef =
// moduleRef@moduleVersion in the path, raw check name in the query) so the link
// matches the ones the backend already emits and the web router resolves.
func cloudChecksPageURL(orgName string, check cloudapi.Check) string {
	if orgName == "" || check.ModuleRef == "" {
		return ""
	}
	return fmt.Sprintf("https://dagger.cloud/%s/checks/%s@%s?check=%s",
		orgName, check.ModuleRef, check.ModuleVersion, check.Name)
}
