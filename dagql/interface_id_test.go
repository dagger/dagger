package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInterfaceIDTargets(t *testing.T) {
	srv := newDagqlServerForTest(t, &reflectedAccessorTestObject{})
	iface := NewInterface("Server", "")
	field := func(arg InputSpec) FieldSpec {
		return FieldSpec{Name: "serve", Type: String(""), Args: NewInputSpecs(arg)}
	}
	iface.AddField(InterfaceFieldSpec{FieldSpec: field(InputSpec{Name: "listener", Type: ID[*reflectedAccessorTestObject]{}})})
	srv.InstallInterface(iface)
	for _, target := range []string{"Socket", "ReflectedAccessorTestObject"} {
		t.Run(target, func(t *testing.T) {
			class := NewClass[*reflectedAccessorTestObject](srv)
			arg := InputSpec{Name: "listener", Type: AnyID{}}
			arg.Directives = append(arg.Directives, ExpectedTypeDirective(target))
			class.Extend(field(arg), nil)
			want := target == "ReflectedAccessorTestObject"
			require.Equal(t, want, iface.Satisfies(class, ""))
			require.Equal(t, want, srv.typeConditionMatchesObject("Server", class))
		})
	}
}
