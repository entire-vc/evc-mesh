package middleware

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestAgentProjectWriteDenial(t *testing.T) {
	for _, tc := range []struct {
		name, role, want string
		err              error
	}{
		{name: "viewer", role: domain.ProjectRoleViewer, want: "agent project viewer is read-only in this project"},
		{name: "member", role: domain.ProjectRoleMember},
		{name: "admin", role: domain.ProjectRoleAdmin},
		{name: "no membership", want: "agent is not a member of this project"},
		{name: "failed lookup", role: domain.ProjectRoleMember, err: errors.New("unavailable"), want: projectRoleLookupFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, agentProjectWriteDenial(tc.role, tc.err))
		})
	}
}

func TestProjectWriteDenialPreservesVisibilityRefusals(t *testing.T) {
	missing := apierror.NotFound("Task")
	require.Same(t, missing, writeAccessError("project access denied", missing))
	require.Nil(t, writeAccessError("", missing))
	require.Equal(t, apierror.Forbidden(projectViewerWriteDenied), writeAccessError(projectViewerWriteDenied, missing))
}
