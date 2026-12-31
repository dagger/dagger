package idtui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/muesli/termenv"

	callpbv1 "github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
)

func TestRenderStringLiteralSize(t *testing.T) {
	limit := strings.Repeat("x", 255) + "\n"
	for _, tc := range []struct {
		name, input, want string
	}{
		{"empty", "", `""`},
		{"at limit", limit, fmt.Sprintf("%q", limit)},
		{"one byte over", limit + "x", "<257 bytes>"},
		{"multibyte", strings.Repeat("é", 129), "<258 bytes>"},
		{"large file", strings.Repeat("x", 150_000), "<150000 bytes>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
			lit := &callpbv1.Literal{Value: &callpbv1.Literal_String_{String_: tc.input}}
			newRenderer(dagui.NewDB(), 0, dagui.FrontendOpts{}, true).renderLiteral(out, lit)
			if got := buf.String(); got != tc.want {
				t.Errorf("rendered %d bytes (%.32q...), want %q", len(got), got, tc.want)
			}
		})
	}
}
