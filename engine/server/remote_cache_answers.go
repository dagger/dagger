package server

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// The restores of a set record what the set's files answered each call that can
// differ with (dagql.AnswerIndex), and the sessions of a claim take the answers
// of the claim's sets first (dagql.Cache.PreferAnswers). The service says which
// sets those are (protocol.ClaimSets), with a restore or as it answers the
// engine's claims, so it can say so before or after the claim's sessions start.
// The sets and their indexes are kept as long as the process.

// setPreferences has the sets' indexes, the claims' sets and the live sessions
// that have a claim.
type setPreferences struct {
	cache *dagql.Cache

	mu sync.Mutex
	// indexes are by set, and claims the sets of each claim, the first first.
	indexes map[string]*dagql.AnswerIndex
	claims  map[string][]string
	// sessions are the claim of each live session that has one.
	sessions map[string]string
}

func newSetPreferences(cache *dagql.Cache) *setPreferences {
	return &setPreferences{
		cache:    cache,
		indexes:  map[string]*dagql.AnswerIndex{},
		claims:   map[string][]string{},
		sessions: map[string]string{},
	}
}

// indexLocked returns the index of set's files.
func (p *setPreferences) indexLocked(set string) *dagql.AnswerIndex {
	index := p.indexes[set]
	if index == nil {
		index = p.cache.NewAnswerIndex()
		p.indexes[set] = index
	}
	return index
}

func (p *setPreferences) index(set string) *dagql.AnswerIndex {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.indexLocked(set)
}

// preferLocked has session take first the answers of the sets of its claim. A
// session whose claim has none yet keeps what it is answered from now on.
func (p *setPreferences) preferLocked(session, claim string) {
	var indexes []*dagql.AnswerIndex
	for _, set := range p.claims[claim] {
		indexes = append(indexes, p.indexLocked(set))
	}
	p.cache.PreferAnswers(session, indexes...)
}

// name takes what the service says of claims' sets.
func (p *setPreferences) name(claims []protocol.ClaimSets) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range claims {
		if slices.Equal(p.claims[c.Claim], c.Sets) {
			continue
		}
		p.claims[c.Claim] = slices.Clone(c.Sets)
		for session, claim := range p.sessions {
			if claim == c.Claim {
				p.preferLocked(session, claim)
			}
		}
	}
}

// sessionStarted is called before the session makes a call. claim is "" for a
// session that has none, which is answered as any session is.
func (p *setPreferences) sessionStarted(session, claim string) {
	if claim == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessions[session] = claim
	p.preferLocked(session, claim)
}

func (p *setPreferences) sessionEnded(session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sessions, session)
}

// PreferSets has the sessions of claims take first what the files of their
// sets answered.
func (a *RemoteCacheAdapter) PreferSets(claims []protocol.ClaimSets) {
	a.sets.name(claims)
}

// SweepAnswers drops what the files of set answered with values that are gone
// (dagql.Cache.SweepAnswers).
func (a *RemoteCacheAdapter) SweepAnswers(ctx context.Context, set string) {
	a.sets.cache.SweepAnswers(ctx, a.sets.index(set))
}

// RecordAnswers has the merge of a checked part of a file of set record what it
// answers (dagql.CheckedValues.RecordAnswers).
func (a *RemoteCacheAdapter) RecordAnswers(checked *dagql.CheckedValues, set string, built time.Time) {
	checked.RecordAnswers(a.sets.index(set), built)
}
