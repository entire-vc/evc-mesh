package middleware

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWorkspaceMiddleware_NoAutocommitSetConfig asserts statically that
// workspace.go no longer issues a dead autocommit
// set_config('app.current_workspace_id', ..., true) query against pooled
// connections outside a transaction.
func TestWorkspaceMiddleware_NoAutocommitSetConfig(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "workspace.go", nil, 0)
	require.NoError(t, err)

	var offenders []string
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			val = lit.Value
		}
		lower := strings.ToLower(val)
		if strings.Contains(lower, "set_config") || strings.Contains(lower, "app.current_workspace_id") {
			offenders = append(offenders, fset.Position(lit.Pos()).String()+": "+val)
		}
		return true
	})

	require.Empty(t, offenders, "workspace.go must not contain autocommit set_config calls")
}
