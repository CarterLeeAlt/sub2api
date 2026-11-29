package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVertexAPIHost(t *testing.T) {
	require.Equal(t, "aiplatform.googleapis.com", vertexAPIHost("global"))
	require.Equal(t, "aiplatform.us.rep.googleapis.com", vertexAPIHost("us"))
	require.Equal(t, "aiplatform.eu.rep.googleapis.com", vertexAPIHost("eu"))
	require.Equal(t, "us-central1-aiplatform.googleapis.com", vertexAPIHost("us-central1"))
}

func TestAccountVertexLocationResolvesPerModel(t *testing.T) {
	account := &Account{Platform: PlatformAnthropic, Type: AccountTypeServiceAccount,
		Credentials: map[string]any{
			"location":               "us-east5",
			"vertex_model_locations": map[string]any{"claude-sonnet-4-6": "global"},
		},
	}
	require.Equal(t, "global", account.VertexLocation("claude-sonnet-4-6"))
	require.Equal(t, "us-east5", account.VertexLocation("claude-haiku-4-5@20251001"))
	require.Equal(t, "us-east5", account.VertexLocation(""))
	require.Equal(t, vertexDefaultLocation, (&Account{}).VertexLocation(""))
	require.Equal(t, vertexDefaultLocation, (*Account)(nil).VertexLocation(""))
}

func TestBuildVertexAnthropicURLMultiRegionHost(t *testing.T) {
	got, err := buildVertexAnthropicURL("my-project", "us", "claude-sonnet-4-5@20250929", true)
	require.NoError(t, err)
	require.Equal(t, "https://aiplatform.us.rep.googleapis.com/v1/projects/my-project/locations/us/publishers/anthropic/models/claude-sonnet-4-5@20250929:streamRawPredict", got)
}
