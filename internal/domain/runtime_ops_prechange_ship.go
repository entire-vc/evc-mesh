package domain

import (
	"strings"

	"github.com/google/uuid"
)

const RuntimeOpsPrechangeSHIPV1 = "ops-prechange-ship/v1"

type RuntimeOpsPrechangeSHIPPins struct {
	RuntimeOpsPrechangeReviewPins
	ReleaseID uuid.UUID `json:"release_id"`
}

type RuntimeOpsPrechangeSHIPInput struct {
	RuntimeOpsPrechangeSHIPPins
	Body string `json:"body"`
}

func (in RuntimeOpsPrechangeSHIPInput) Valid() bool {
	return in.valid() && in.ReleaseID != uuid.Nil &&
		!strings.ContainsRune(in.Body, 0) && in.matchesSHIP(in.Body)
}

type RuntimeOpsPrechangeSHIP struct {
	Schema        string    `json:"schema"`
	ReservationID uuid.UUID `json:"reservation_id"`
	ShipCommentID uuid.UUID `json:"ship_comment_id"`
	Replayed      bool      `json:"replayed"`
}
