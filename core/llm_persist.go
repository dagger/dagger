package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/dagger/dagger/dagql"
)

var _ dagql.PersistedObject = (*LLM)(nil)
var _ dagql.PersistedObjectDecoder = (*LLM)(nil)
var _ dagql.HasDecodedDependencyResults = (*LLM)(nil)

// persistedLLMPayload is a conversation as the engine's store saves it.
//
// A conversation is a chain of values, each made from the one before by one
// call, and every value holds the whole message history. Saving a value
// retains every value before it (each one's call names its receiver), so
// each row is written as a difference from its receiver's: the messages it
// shares with the receiver, counted from the start, are named by row, and
// only the rest are written. A chain of N steps then takes space in
// proportion to its messages, not to their square. The same goes for the
// tool bindings, which rarely change from one step to the next.
//
// What the value refers to is named by row: the workspace, the expertise, the
// skill directories, the MCP services, the bound tool objects. Each is a
// dependency of the conversation's row, so the row already owns it.
//
// Credentials, provider clients and a step's scratch state are not saved: a
// session resolves the endpoint again, as it does for a conversation it made.
type persistedLLMPayload struct {
	// BaseResultID is the receiver's row when the value is written as a
	// difference from it, and BaseMessages how many of its messages, from
	// the start, this value begins with.
	BaseResultID uint64        `json:"baseResultID,omitempty"`
	BaseMessages int           `json:"baseMessages,omitempty"`
	Messages     []*LLMMessage `json:"messages,omitempty"`

	Model                      string   `json:"model,omitempty"`
	Provider                   string   `json:"provider,omitempty"`
	ReasoningEffort            string   `json:"reasoningEffort,omitempty"`
	DisableDefaultSystemPrompt bool     `json:"disableDefaultSystemPrompt,omitempty"`
	MaxSteps                   int      `json:"maxSteps,omitempty"`
	OwnerAgentHandle           string   `json:"ownerAgentHandle,omitempty"`
	ToolsOwnerAgent            string   `json:"toolsOwnerAgent,omitempty"`
	ComposingExpertise         []string `json:"composingExpertise,omitempty"`

	ExpertiseResultIDs []uint64 `json:"expertiseResultIDs,omitempty"`
	WorkspaceResultID  uint64   `json:"workspaceResultID,omitempty"`

	// BaseTools says the tool bindings are the receiver's.
	BaseTools  bool                    `json:"baseTools,omitempty"`
	Tools      []persistedLLMTool      `json:"tools,omitempty"`
	SkillDirs  []persistedLLMSkillDir  `json:"skillDirs,omitempty"`
	MCPServers []persistedLLMMCPServer `json:"mcpServers,omitempty"`
}

// persistedLLMTool is one tool binding. A bound object that was loaded is
// named by its row, and one still held by reference by its recipe. Either
// way the binding is restored by reference: the object is loaded when a tool
// is first called on it, through the session's own checks.
type persistedLLMTool struct {
	ObjectResultID uint64   `json:"objectResultID,omitempty"`
	ObjectID       string   `json:"objectID,omitempty"`
	Except         []string `json:"except,omitempty"`
	Owner          string   `json:"owner,omitempty"`
	Version        int      `json:"version,omitempty"`
}

type persistedLLMSkillDir struct {
	DirectoryResultID uint64 `json:"directoryResultID,omitempty"`
	Owner             string `json:"owner,omitempty"`
}

type persistedLLMMCPServer struct {
	Name            string `json:"name"`
	ServiceResultID uint64 `json:"serviceResultID,omitempty"`
}

var persistedLLMVisitor = persistedStructVisitor("", func(p *persistedLLMPayload, w *persistedRefWalker) error {
	if err := w.child("baseResultID", &p.BaseResultID); err != nil {
		return err
	}
	if err := w.children("expertiseResultIDs", p.ExpertiseResultIDs); err != nil {
		return err
	}
	if err := w.child("workspaceResultID", &p.WorkspaceResultID); err != nil {
		return err
	}
	for i := range p.Tools {
		tool := w.at("tools").index(i)
		if err := tool.child("objectResultID", &p.Tools[i].ObjectResultID); err != nil {
			return err
		}
		if err := tool.callID("objectID", &p.Tools[i].ObjectID); err != nil {
			return err
		}
	}
	for i := range p.SkillDirs {
		if err := w.at("skillDirs").index(i).child("directoryResultID", &p.SkillDirs[i].DirectoryResultID); err != nil {
			return err
		}
	}
	for i := range p.MCPServers {
		if err := w.at("mcpServers").index(i).child("serviceResultID", &p.MCPServers[i].ServiceResultID); err != nil {
			return err
		}
	}
	return nil
})

var _ dagql.PersistedPartsDescriber = (*LLM)(nil)

// DescribePersistedParts says a conversation has no parts of its own: its
// content is in the rows it names. The cache describes every result's parts
// as it reports the call that made it, and a conversation is made on every
// step: this spares each of them an encoding nothing would read.
func (*LLM) DescribePersistedParts(context.Context, *dagql.PersistEncodeContext) (dagql.PersistedPartsDescription, bool, error) {
	return dagql.PersistedPartsDescription{}, true, nil
}

func (llm *LLM) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if llm == nil || llm.mcp == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted LLM: nil LLM")
	}
	m := llm.mcp
	if m.standalone || m.scopeBase.Self() != nil {
		// A server of tools with no conversation driving it (dagger mcp)
		// belongs to the client it serves.
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted LLM: a standalone tool server is not saved")
	}
	payload := persistedLLMPayload{
		Messages:                   llm.Messages,
		Model:                      llm.model,
		Provider:                   llm.provider,
		ReasoningEffort:            llm.reasoningEffort,
		DisableDefaultSystemPrompt: llm.disableDefaultSystemPrompt,
		MaxSteps:                   llm.maxSteps,
		OwnerAgentHandle:           llm.OwnerAgentHandle,
		ToolsOwnerAgent:            m.ownerAgent,
		ComposingExpertise:         llm.ComposingExpertise,
	}

	m.mu.Lock()
	tools := slices.Clone(m.boundTools)
	m.mu.Unlock()

	// The receiver's value, when the cache holds one, is what this one was
	// made from: write what it shares with it by reference.
	var base *LLM
	if recv, recvID := enc.ReceiverValue(); recvID != 0 {
		if recvLLM, ok := recv.(*LLM); ok && recvLLM != nil && recvLLM.mcp != nil {
			base = recvLLM
			shared := sharedLLMMessagePrefix(base.Messages, llm.Messages)
			base.mcp.mu.Lock()
			sameTools := sameBoundTools(base.mcp.boundTools, tools)
			base.mcp.mu.Unlock()
			if shared > 0 {
				payload.BaseMessages = shared
				payload.Messages = llm.Messages[shared:]
			}
			if sameTools && len(tools) > 0 {
				payload.BaseTools = true
			}
			if payload.BaseMessages > 0 || payload.BaseTools {
				payload.BaseResultID = recvID
			}
		}
	}

	for _, entry := range llm.Expertise {
		id, err := encodePersistedObjectRef(enc, entry, "LLM expertise")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.ExpertiseResultIDs = append(payload.ExpertiseResultIDs, id)
	}
	if m.workspace.Self() != nil {
		id, err := encodePersistedObjectRef(enc, m.workspace, "LLM workspace")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.WorkspaceResultID = id
	}
	if !payload.BaseTools {
		for _, bound := range tools {
			tool, err := encodePersistedLLMTool(enc, bound)
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			payload.Tools = append(payload.Tools, tool)
		}
	}
	for _, skills := range m.skillDirs {
		id, err := encodePersistedObjectRef(enc, skills.Directory, "LLM skill directory")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.SkillDirs = append(payload.SkillDirs, persistedLLMSkillDir{DirectoryResultID: id, Owner: skills.Owner})
	}
	for _, name := range slices.Sorted(maps.Keys(m.mcpServers)) {
		server := m.mcpServers[name]
		if server == nil || server.Service.Self() == nil {
			continue
		}
		id, err := encodePersistedObjectRef(enc, server.Service, "LLM MCP server")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.MCPServers = append(payload.MCPServers, persistedLLMMCPServer{Name: name, ServiceResultID: id})
	}
	return encodePersistedObjectPayload(payload)
}

func encodePersistedLLMTool(enc *dagql.PersistEncodeContext, bound boundTool) (persistedLLMTool, error) {
	tool := persistedLLMTool{Except: bound.Except, Owner: bound.Owner, Version: bound.Version}
	held := bound.heldRef
	if bound.object != nil {
		held = bound.object
	}
	var err error
	switch {
	case held != nil:
		tool.ObjectResultID, err = encodePersistedObjectRef(enc, held, "LLM tool object")
	case bound.id != nil && !bound.id.IsHandle():
		tool.ObjectID, err = encodePersistedCallID(enc, bound.id)
	default:
		err = fmt.Errorf("encode persisted LLM: tool binding %q has neither a loaded object nor a recipe", bound.typeName())
	}
	return tool, err
}

// sharedLLMMessagePrefix counts the messages two histories share from the
// start. Messages are immutable once recorded and shared between a
// conversation and those made from it, so the same message is the same
// pointer.
func sharedLLMMessagePrefix(base, messages []*LLMMessage) int {
	n := 0
	for n < len(base) && n < len(messages) && base[n] == messages[n] {
		n++
	}
	return n
}

// sameBoundTools reports whether two conversations hold the same tool
// bindings: a conversation made from another keeps its bindings as they are
// unless a call bound or rebound one.
func sameBoundTools(a, b []boundTool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// The types are compared by name and defining schema: a class is
		// not a comparable value.
		if a[i].id != b[i].id || a[i].typeName() != b[i].typeName() || a[i].definingSchema != b[i].definingSchema ||
			a[i].Owner != b[i].Owner || a[i].Version != b[i].Version ||
			!slices.Equal(a[i].Except, b[i].Except) {
			return false
		}
		if (a[i].object == nil) != (b[i].object == nil) {
			return false
		}
		if a[i].object == nil {
			continue
		}
		aID, aErr := a[i].object.ID()
		bID, bErr := b[i].object.ID()
		if aErr != nil || bErr != nil || aID == nil || bID == nil ||
			!aID.IsHandle() || !bID.IsHandle() || aID.EngineResultID() != bID.EngineResultID() {
			return false
		}
	}
	return true
}

// DecodePersistedObject rebuilds a saved conversation. Every failure is a
// miss (dagql.ErrPersistedDecodeMiss): a conversation that cannot be rebuilt
// from the store is replayed from its recipe, as one that was never saved is.
func (*LLM) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (_ dagql.Typed, rerr error) {
	defer func() {
		if rerr != nil {
			rerr = fmt.Errorf("decode persisted LLM: %w: %w", dagql.ErrPersistedDecodeMiss, rerr)
		}
	}()
	var payload persistedLLMPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("payload: %w", err)
	}

	llm := &LLM{
		Messages:                   payload.Messages,
		ComposingExpertise:         payload.ComposingExpertise,
		OwnerAgentHandle:           payload.OwnerAgentHandle,
		model:                      payload.Model,
		provider:                   payload.Provider,
		reasoningEffort:            payload.ReasoningEffort,
		disableDefaultSystemPrompt: payload.DisableDefaultSystemPrompt,
		maxSteps:                   payload.MaxSteps,
		mcp:                        newMCP(),
		endpointMtx:                &sync.Mutex{},
	}
	llm.mcp.ownerAgent = payload.ToolsOwnerAgent

	var base *LLM
	if payload.BaseResultID != 0 {
		baseRes, err := loadPersistedObjectResultByResultID[*LLM](ctx, dec, payload.BaseResultID, "LLM receiver")
		if err != nil {
			return nil, err
		}
		base = baseRes.Self()
		if base == nil || base.mcp == nil {
			return nil, fmt.Errorf("receiver row %d holds no conversation", payload.BaseResultID)
		}
	}
	if payload.BaseMessages != 0 {
		if base == nil || payload.BaseMessages < 0 || payload.BaseMessages > len(base.Messages) {
			return nil, fmt.Errorf("shares %d messages with a receiver that has no such history", payload.BaseMessages)
		}
		messages := make([]*LLMMessage, 0, payload.BaseMessages+len(payload.Messages))
		messages = append(messages, base.Messages[:payload.BaseMessages]...)
		messages = append(messages, payload.Messages...)
		llm.Messages = messages
	}
	for i, message := range llm.Messages {
		if message == nil {
			return nil, fmt.Errorf("message %d is null", i)
		}
	}

	for _, id := range payload.ExpertiseResultIDs {
		entry, err := loadPersistedObjectResultByResultID[*Expertise](ctx, dec, id, "LLM expertise")
		if err != nil {
			return nil, err
		}
		llm.Expertise = append(llm.Expertise, entry)
	}
	if payload.WorkspaceResultID != 0 {
		ws, err := loadPersistedObjectResultByResultID[*Workspace](ctx, dec, payload.WorkspaceResultID, "LLM workspace")
		if err != nil {
			return nil, err
		}
		llm.mcp.workspace = ws
	}

	switch {
	case payload.BaseTools:
		if base == nil {
			return nil, fmt.Errorf("shares tool bindings with no receiver")
		}
		base.mcp.mu.Lock()
		llm.mcp.boundTools = slices.Clone(base.mcp.boundTools)
		base.mcp.mu.Unlock()
	default:
		for _, tool := range payload.Tools {
			bound, err := decodePersistedLLMTool(ctx, dec, tool)
			if err != nil {
				return nil, err
			}
			llm.mcp.boundTools = append(llm.mcp.boundTools, bound)
		}
	}
	for _, skills := range payload.SkillDirs {
		dir, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, skills.DirectoryResultID, "LLM skill directory")
		if err != nil {
			return nil, err
		}
		if dir.Self() == nil {
			return nil, fmt.Errorf("skill directory row %d is missing", skills.DirectoryResultID)
		}
		llm.mcp.skillDirs = append(llm.mcp.skillDirs, ownedSkillDirectory{Directory: dir, Owner: skills.Owner})
	}
	for _, server := range payload.MCPServers {
		svc, err := loadPersistedObjectResultByResultID[*Service](ctx, dec, server.ServiceResultID, "LLM MCP server")
		if err != nil {
			return nil, err
		}
		if svc.Self() == nil {
			return nil, fmt.Errorf("MCP server %q's service row %d is missing", server.Name, server.ServiceResultID)
		}
		llm.mcp.mcpServers[server.Name] = &MCPServerConfig{Name: server.Name, Service: svc}
	}
	return llm, nil
}

// decodePersistedLLMTool restores one tool binding by reference: the bound
// object's recipe, and the type and schema its module defines, which is all
// the toolset needs. The object's value is not decoded here. It is loaded
// when a tool is first called on it (MCP.boundToolObject), through the
// loading session's own checks. Keep a held row distinct from a lazy
// recipe so a missing resource is refused rather than acquired on replay.
func decodePersistedLLMTool(ctx context.Context, dec *dagql.PersistDecodeContext, tool persistedLLMTool) (boundTool, error) {
	srv := dec.Server()
	if srv == nil {
		return boundTool{}, fmt.Errorf("tool binding: no dagql server")
	}
	bound := boundTool{Except: tool.Except, Owner: tool.Owner, Version: tool.Version}
	switch {
	case tool.ObjectResultID != 0:
		ref, err := dec.HeldResultRef(ctx, tool.ObjectResultID)
		if err != nil {
			return boundTool{}, fmt.Errorf("held tool object row %d: %w", tool.ObjectResultID, err)
		}
		bound.heldRef = ref
		frame, err := dec.ResultCall(ctx, tool.ObjectResultID)
		if err != nil {
			return boundTool{}, fmt.Errorf("tool object row %d: %w", tool.ObjectResultID, err)
		}
		bound.id, err = frame.RecipeID(ctx)
		if err != nil {
			return boundTool{}, fmt.Errorf("tool object row %d recipe: %w", tool.ObjectResultID, err)
		}
	case tool.ObjectID != "":
		id, err := decodePersistedCallID(dec, tool.ObjectID)
		if err != nil {
			return boundTool{}, err
		}
		bound.id = id
	default:
		return boundTool{}, fmt.Errorf("tool binding names no object")
	}
	if bound.id == nil || bound.id.IsHandle() {
		return boundTool{}, fmt.Errorf("tool binding has no recipe")
	}
	objType, definingServer, ok, err := srv.ObjectTypeAndServerForID(ctx, bound.id)
	if err != nil {
		return boundTool{}, fmt.Errorf("tool binding type: %w", err)
	}
	if !ok || objType == nil || definingServer == nil {
		return boundTool{}, fmt.Errorf("tool binding type %q is not defined", bound.id.Type().NamedType())
	}
	bound.objType = objType
	bound.definingSchema = definingServer.Schema()
	return bound, nil
}

// DecodedDependencyResults reports the modules a decoded conversation's tool
// bindings took their types from. The saved payload names each bound object,
// not the module that defines its type: that comes from the schema resolved
// while decoding, which only the decoding session owns. The row must own it,
// as the row of a conversation made in this engine does
// (AttachDependencyResults), so the bindings stay usable after that session.
func (llm *LLM) DecodedDependencyResults() []dagql.AnyResult {
	if llm == nil || llm.mcp == nil {
		return nil
	}
	llm.mcp.mu.Lock()
	defer llm.mcp.mu.Unlock()
	var deps []dagql.AnyResult
	for _, bound := range llm.mcp.boundTools {
		mod, ok := ModuleObjectTypeModule(bound.objType)
		if !ok || mod.Self() == nil {
			continue
		}
		if _, cached := dagql.CacheResultNumber(mod); cached {
			deps = append(deps, mod)
		}
	}
	return deps
}
