package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

func TestPrechangeHandback_VerdictHistory(t *testing.T) {
	reviewer, owner := uuid.New(), uuid.New()
	currentAt := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	head, otherHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	comment := func(author uuid.UUID, at time.Time, body string) prechangeComment {
		return prechangeComment{
			ID: uuid.New(), AuthorID: author, ActorType: domain.ActorTypeAgent,
			Body: body, ChangedAt: at,
		}
	}
	ship := comment(reviewer, currentAt, "Handed over to Owner.\n\n**Verify: SHIP @"+head+"**")
	earlier := comment(reviewer, currentAt.Add(-time.Hour), "Verify: SHIP @"+otherHead)
	commentary := comment(reviewer, currentAt.Add(time.Minute), "Status update.\n> Verify: SHIP @"+otherHead)
	tied := comment(reviewer, currentAt, "Verify: SHIP @"+head)
	editedMalformed := comment(reviewer, currentAt.Add(time.Minute), "Verify: SHIP @"+otherHead[:8])
	editedOtherHead := comment(reviewer, currentAt.Add(time.Minute), "Verify: SHIP @"+otherHead)
	veto := comment(owner, currentAt.Add(time.Minute), "Follow-up after the review.\n\n**Verify: BLOCKED**")

	// The production query sorts by effective change time (including edits), newest first.
	cases := []struct {
		name     string
		comments []prechangeComment
		want     *prechangeComment
		wantHead string
	}{
		{
			name:     "reviewer commentary and earlier SHIP preserve the exact verdict",
			comments: []prechangeComment{commentary, ship, earlier},
			want:     &ship, wantHead: head,
		},
		{
			name:     "two otherwise valid signatures at the same timestamp are ambiguous",
			comments: []prechangeComment{ship, tied},
		},
		{
			name:     "a later edit with a malformed head cannot revive the previous SHIP",
			comments: []prechangeComment{editedMalformed, ship},
		},
		{
			name:     "a later exact SHIP binds its new head",
			comments: []prechangeComment{editedOtherHead, ship},
			want:     &editedOtherHead, wantHead: otherHead,
		},
		{
			name:     "a late veto by the original owner invalidates the reviewer's SHIP",
			comments: []prechangeComment{veto, ship, earlier},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, gotHead, signedAt, ok := prechangeVerdict(tc.comments, reviewer)
			if tc.want == nil {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			require.Equal(t, tc.want.ID, id)
			require.Equal(t, tc.wantHead, gotHead)
			require.Equal(t, tc.want.ChangedAt, signedAt)
		})
	}
}
