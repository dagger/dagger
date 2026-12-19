// Package shareauth checks service access at import, after the engine verifies
// the recipient's session key. No credential is part of a service or socket ID.
package shareauth

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"strings"

	"github.com/dagger/dagger/internal/clientidentity"
)

const CloudIssuer = "https://api.dagger.cloud"

// Rule is the wire format. Peer and Cloud names have already been resolved
// by the owner. Only CI rules contain a repository and branch.
type Rule struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func Audience(owner, name string) string {
	id, err := clientidentity.PeerID(owner)
	if err != nil {
		return ""
	}
	return "https://dagger.io/share/" + id + "/" + name
}

var (
	cloudName = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
	hostName  = regexp.MustCompile("^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$")
	segment   = regexp.MustCompile("^[a-zA-Z0-9._-]+$")
)

func ValidCloudName(kind, value string) bool {
	valid := func(name string) bool { return len(name) <= 39 && cloudName.MatchString(name) }
	switch kind {
	case "org":
		return valid(value)
	case "user":
		address, err := mail.ParseAddress(value)
		return err == nil && address.Address == value && !strings.ContainsAny(value, "/?#")
	case "token":
		org, name, _ := strings.Cut(value, "/")
		return valid(org) && valid(name)
	}
	return false
}

type job struct {
	issuer, project, branch string
	matches                 func(job, claims) bool
}

func githubJob(j job, c claims) bool {
	return c.Event != "" && !strings.HasPrefix(c.Event, "pull_request") &&
		c.Repository == j.project && c.Ref == "refs/heads/"+j.branch
}

func gitlabJob(j job, c claims) bool {
	return c.Project == j.project && c.Ref == j.branch &&
		(c.JobProject == "" || c.JobProject == j.project) &&
		c.Source != "" && c.Source != "merge_request_event" && c.Source != "external_pull_request_event"
}

func parseJob(rule Rule) (job, error) {
	invalid := fmt.Errorf("expected %s://HOST/OWNER/REPO@BRANCH", rule.Kind)
	path, branch, ok := strings.Cut(rule.ID, "@")
	host, repo, _ := strings.Cut(path, "/")
	if !ok || !hostName.MatchString(host) || strings.Contains(host, "..") ||
		!strings.Contains(repo, "/") || strings.Contains(branch, "..") {
		return job{}, invalid
	}
	for _, part := range strings.Split(repo+"/"+branch, "/") {
		if !segment.MatchString(part) || part == "." || part == ".." {
			return job{}, invalid
		}
	}
	switch rule.Kind {
	case "github":
		if host != "github.com" || strings.Count(repo, "/") != 1 {
			return job{}, invalid
		}
		return job{githubIssuer, repo, branch, githubJob}, nil
	case "gitlab":
		return job{"https://" + host, repo, branch, gitlabJob}, nil
	}
	return job{}, invalid
}

type Policy struct {
	peers    []string
	cloud    []Rule
	jobs     []job
	audience string
}

func New(owner, name string, rules []Rule, gitlabHosts []string) (*Policy, error) {
	if len(rules) == 0 || len(rules) > 64 {
		return nil, errors.New("expected 1 to 64 access rules")
	}
	p := &Policy{audience: Audience(owner, name)}
	for _, rule := range rules {
		if rule.ID == "" || len(rule.ID) > 1024 {
			return nil, errors.New("invalid access rule")
		}
		switch rule.Kind {
		case "peer":
			if !clientidentity.ValidFingerprint(rule.ID) {
				return nil, errors.New("invalid peer fingerprint")
			}
			p.peers = append(p.peers, rule.ID)
		case "org", "user", "token":
			p.cloud = append(p.cloud, rule)
		case "github", "gitlab":
			j, err := parseJob(rule)
			if err != nil {
				return nil, err
			}
			// Only the engine operator can add network destinations. A share
			// owner must never be able to turn the engine into an HTTP proxy.
			if rule.Kind == "gitlab" && j.issuer != "https://gitlab.com" {
				if j.issuer == githubIssuer || j.issuer == CloudIssuer || !slices.Contains(gitlabHosts, strings.TrimPrefix(j.issuer, "https://")) {
					return nil, errors.New("add this GitLab hostname to DAGGER_GITLAB_HOSTS on the engine")
				}
			}
			p.jobs = append(p.jobs, j)
		default:
			return nil, errors.New("unknown service access rule")
		}
	}
	return p, nil
}

func (p *Policy) Allows(ctx context.Context, peer string, tokens []string) bool {
	if !clientidentity.ValidFingerprint(peer) {
		return false
	}
	if slices.Contains(p.peers, peer) {
		return true
	}
	if p.audience == "" || len(tokens) > 8 {
		return false
	}
	for _, raw := range tokens {
		if p.verify(ctx, peer, raw) {
			return true
		}
	}
	return false
}

// ValidateJob checks the CLI syntax before the owner starts a service.
func ValidateJob(kind, id string) error {
	_, err := parseJob(Rule{Kind: kind, ID: id})
	return err
}
