package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptionalNullable_UnmarshalJSON(t *testing.T) {
	var payload struct {
		Count OptionalNullable[int]    `json:"count"`
		Name  OptionalNullable[string] `json:"name"`
		Skip  OptionalNullable[int]    `json:"skip"`
	}

	require.NoError(t, json.Unmarshal([]byte(`{"count": 7, "name": null}`), &payload))
	assert.True(t, payload.Count.Present)
	require.NotNil(t, payload.Count.Value)
	assert.Equal(t, 7, *payload.Count.Value)
	assert.True(t, payload.Name.Present)
	assert.Nil(t, payload.Name.Value)
	assert.False(t, payload.Skip.Present)

	// Explicit null clears a previously populated value.
	require.NoError(t, json.Unmarshal([]byte(`null`), &payload.Count))
	assert.True(t, payload.Count.Present)
	assert.Nil(t, payload.Count.Value)

	// Invalid value type returns an unmarshal error.
	var bad OptionalNullable[int]
	assert.Error(t, json.Unmarshal([]byte(`"not-an-int"`), &bad))
}
