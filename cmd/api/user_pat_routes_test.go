package main

import (
	"go/ast"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/apisource"
	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
)

// A personal API token (mpat_) reaches a route only when the path names its
// workspace, plus mw.UserPATWorkspaceFreeRoutes. Every route of the
// authenticated group is read from source (the AST walk the RBAC audit uses)
// and sent as a token holding EVERY scope, with no workspace resolved from the
// path: all of them but the allowlist must answer 403. A new param-less route
// is therefore refused to tokens by construction.
func TestUserPAT_EveryRouteWithoutPathWorkspaceIsRefused(t *testing.T) {
	routes := parseAuditRoutes(t)
	if len(routes) < 300 {
		t.Fatalf("only %d routes read from source; the walk has stopped seeing the registrations", len(routes))
	}
	known := map[string]bool{}
	e := echo.New()
	g := e.Group("/api/v1")
	g.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
			c.Set(mw.ContextKeyUserID, uuid.New())
			c.Set(mw.ContextKeyUserPAT, &domain.UserAPIToken{ID: uuid.New(), WorkspaceID: uuid.New()})
			c.Set(mw.ContextKeyUserPATScopes, []string{domain.UserTokenScopeRead, domain.UserTokenScopeWrite, domain.UserTokenScopeHumanGateAnswer})
			return next(c)
		}
	})
	g.Use(mw.UserPATGuard(nil))
	reached := func(c echo.Context) error { return c.String(http.StatusOK, "handler-reached") }
	for _, r := range routes {
		g.Add(r.method, r.path, reached)
		known[r.method+" /api/v1"+r.path] = true
	}
	for key := range mw.UserPATWorkspaceFreeRoutes {
		if !known[key] {
			t.Errorf("allowlisted route %q is not registered", key)
		}
	}
	for _, r := range routes {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(r.method, "/api/v1"+concretePath(r.path), strings.NewReader("{}")))
		want := http.StatusForbidden
		if mw.UserPATWorkspaceFreeRoutes[r.method+" /api/v1"+r.path] {
			want = http.StatusOK
		}
		if rec.Code != want {
			t.Errorf("%s %s: got %d, want %d", r.method, r.path, rec.Code, want)
		}
	}
}

// The token's guards only work in a fixed place of the group chain:
// UserPATAuth before DualAuth (or DualAuth would 401 it), UserPATGuard after
// WorkspaceRLS and RequireWorkspaceMemberScoped (whose resolved workspace it
// compares) and before RequireTaskProjectMember.
func TestUserPAT_GroupMiddlewareOrder(t *testing.T) {
	fset := token.NewFileSet()
	file, err := apisource.Parse(fset, ".", 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var order []string
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "registerProtectedGroup" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Use" || len(call.Args) != 1 {
				return true
			}
			if recv, ok := sel.X.(*ast.Ident); !ok || recv.Name != "api" {
				return true
			}
			if inner, ok := call.Args[0].(*ast.CallExpr); ok {
				if s, ok := inner.Fun.(*ast.SelectorExpr); ok {
					order = append(order, s.Sel.Name)
				}
			}
			return true
		})
		return false
	})
	pos := func(name string) int {
		for i, n := range order {
			if n == name {
				return i
			}
		}
		t.Fatalf("%s is not mounted on the group; order read: %v", name, order)
		return -1
	}
	if pos("UserPATAuth") >= pos("DualAuth") {
		t.Errorf("UserPATAuth must run before DualAuth: %v", order)
	}
	guard := pos("UserPATGuard")
	if pos("WorkspaceRLS") >= guard || pos("RequireWorkspaceMemberScoped") >= guard || guard >= pos("RequireTaskProjectMember") {
		t.Errorf("UserPATGuard must run after WorkspaceRLS and RequireWorkspaceMemberScoped and before RequireTaskProjectMember: %v", order)
	}
}
