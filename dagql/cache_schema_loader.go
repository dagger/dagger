package dagql

import (
	"context"
	"fmt"
)

// SchemaModuleCandidate keeps the installed operational Module separate from
// its implementation-scoped comparison row. Only schema recovery uses it.
type SchemaModuleCandidate struct {
	ModuleResultID uint64
	ScopedResultID uint64
}

func (c *Cache) LoadResultByResultIDForSchema(ctx context.Context, sessionID string, dag *Server, recordedID uint64, installed []SchemaModuleCandidate) (AnyResult, error) {
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("load schema module %d: %w", recordedID, err)
	}
	lookup, err := c.schemaModuleLookup(ctx, sessionID, recordedID, installed)
	var result AnyResult
	if err == nil {
		result, err = c.loadSelectedResultByResultID(ctx, sessionID, dag, recordedID, lookup)
	}
	if op.finish(err == nil && result != nil) {
		return nil, fmt.Errorf("load schema module %d: %w: %q", recordedID, ErrCacheSessionReleased, sessionID)
	}
	return result, err
}

// sameImplementationLocked reports whether two module rows are one module's
// code: they are of one class, or have one implementation digest. Two loads of a
// module are two runs, whose classes that digest doesn't join
// (call.ExtraDigestLabelLookupOnly), and a call that takes the module as its code
// answers for both (keyDerivation.codeOfRef). Requires egraphMu.
func (c *Cache) sameImplementationLocked(a, b *sharedResult) bool {
	if c.sharesClassLocked(a.id, b.id) {
		return true
	}
	implementation := a.loadResultCall().ContentDigest()
	return implementation != "" && implementation == b.loadResultCall().ContentDigest()
}

func (c *Cache) schemaModuleLookup(ctx context.Context, sessionID string, recordedID uint64, installed []SchemaModuleCandidate) (sharedResultLookup, error) {
	if recordedID == 0 {
		return sharedResultLookup{}, fmt.Errorf("resolve result: zero result ID")
	}
	if sessionID == "" {
		return sharedResultLookup{}, fmt.Errorf("schema module selection requires session ID")
	}
	c.lockGraphFor(ctx, workLookup)
	defer c.egraphMu.Unlock()
	recorded := c.resultsByID[sharedResultID(recordedID)]
	if recorded == nil {
		return sharedResultLookup{}, fmt.Errorf("resolve result %d: missing shared result", recordedID)
	}
	var selected *sharedResult
	for _, candidate := range installed {
		operational := c.resultsByID[sharedResultID(candidate.ModuleResultID)]
		scoped := c.resultsByID[sharedResultID(candidate.ScopedResultID)]
		if operational == nil || scoped == nil || operational.attachmentState() != resultAttachmentClean || scoped.attachmentState() != resultAttachmentClean {
			continue
		}
		// An inaccessible installed candidate does not suppress the recorded
		// row or the ordinary canonical fallback.
		if !c.sessionSatisfiesResourceRequirementsLocked(sessionID, operational) || !c.sessionSatisfiesResourceRequirementsLocked(sessionID, scoped) {
			continue
		}
		if c.sameImplementationLocked(recorded, scoped) {
			selected = operational
			break
		}
	}
	if selected == nil {
		now := c.clockNow().Unix()
		if (recorded.expiresAtUnix == 0 || recorded.expiresAtUnix > now) && c.sessionSatisfiesResourceRequirementsLocked(sessionID, recorded) {
			selected = recorded
		} else {
			// The module is taken as code, which every entry of its class is.
			selected = c.canonicalEquivalentSharedResultLocked(sessionID, recorded, now, true, false)
		}
	}
	if !c.sessionSatisfiesResourceRequirementsLocked(sessionID, selected) {
		return sharedResultLookup{}, fmt.Errorf("resolve result %d: session %q has not bound the session resources this result requires", recordedID, sessionID)
	}
	generation := selected.requiredSessionResourcesGen.Load()
	tracked, count, err := c.acquireSessionResultLocked(ctx, sessionID, selected)
	if err != nil {
		return sharedResultLookup{}, err
	}
	return sharedResultLookup{res: selected, requiredGenAtCheck: generation, alreadyTracked: tracked, trackedCount: count}, nil
}
