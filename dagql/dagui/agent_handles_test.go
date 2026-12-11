package dagui

import (
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// TestAgentHandlesNamedBy: the handles a conversation's recipe names are the
// Agent-typed calls' handle arguments anywhere in its closure, including
// inside an ID argument (a tool object holding a worker).
func TestAgentHandlesNamedBy(t *testing.T) {
	agentType := &ast.Type{NamedType: "Agent", NonNull: true}
	llmType := &ast.Type{NamedType: "LLM", NonNull: true}
	handleArg := func(h string) call.IDOpt {
		return call.WithArgs(call.NewArgument("handle", call.NewLiteralString(h), false))
	}
	worker := call.New().Append(agentType, "agent", handleArg("worker"))
	conv := call.New().Append(llmType, "llm").
		Append(llmType, "__withOwnerAgent", handleArg("not-an-agent-call")).
		Append(llmType, "withTools", call.WithArgs(call.NewArgument("object", call.NewLiteralID(worker), false))).
		Append(llmType, "withTools", call.WithArgs(call.NewArgument("object", call.NewLiteralID(worker), false)))

	db := NewDB()
	pb, err := conv.ToProto()
	require.NoError(t, err)
	for dig, c := range pb.GetRecipe().GetCallsByDigest() {
		db.Calls[dig] = c
	}
	handles, err := db.AgentHandlesNamedBy(conv.Digest().String())
	require.NoError(t, err)
	require.Equal(t, []string{"worker"}, handles)

	_, err = db.AgentHandlesNamedBy("xxh3:missing")
	require.Error(t, err)
}
