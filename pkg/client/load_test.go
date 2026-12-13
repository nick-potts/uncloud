package client

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadResponse(t *testing.T) {
	const loaded = `{"stream":"Loaded image: redis:7-alpine\n"}`
	require.NoError(t, checkLoad(strings.NewReader(loaded)))
	require.ErrorContains(t, checkLoad(strings.NewReader(loaded+`{"stream":"Error unpacking image: missing blob\n"}`)), "missing blob")
	require.Error(t, checkLoad(strings.NewReader("")))
	require.Error(t, checkLoad(strings.NewReader(loaded+"{")))
}
