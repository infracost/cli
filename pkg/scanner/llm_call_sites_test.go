package scanner

import (
	"testing"

	projecttype "github.com/infracost/go-proto/pkg/project"
	gotree "github.com/infracost/go-proto/pkg/tree"
	"github.com/infracost/go-proto/pkg/tree/ai"
	"github.com/infracost/go-proto/pkg/tree/ai/code"
	"github.com/infracost/go-proto/pkg/tree/resource"
	"github.com/infracost/go-proto/pkg/tree/value"
	"github.com/infracost/proto/gen/go/infracost/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLLMCallSites(t *testing.T) {
	appTree := &gotree.Tree{AI: ai.AI{Code: code.Code{
		Clients: []code.Client{{
			Resource: resource.Resource{ID: "client-1"},
			Channel:  value.New(code.ChannelProxy, 0, "", nil),
			Provider: value.New("openrouter", 0, "", nil),
		}},
		ModelCalls: []code.ModelCall{{
			Resource: resource.Resource{
				ID: "call-1",
				Definition: resource.Definition{
					SourceRange: &parser.SourceRange{Filename: "app/chat.py", StartLine: 12, EndLine: 12},
				},
			},
			ModelID:     value.New("gpt-4o", 0, "", nil),
			ModelSource: value.New("literal", 0, "", nil),
			ClientID:    value.New("client-1", 0, "", nil),
		}},
	}}}
	tree, err := appTree.ToProto()
	require.NoError(t, err)

	sites, err := llmCallSites(projecttype.AppCode, tree)
	require.NoError(t, err)
	require.Len(t, sites, 1)
	assert.Equal(t, "app/chat.py", sites[0].Filename)
	assert.Equal(t, int64(12), sites[0].StartLine)
	assert.Equal(t, "gpt-4o", sites[0].Model)
	assert.Equal(t, "openrouter", sites[0].Provider)
	assert.Equal(t, code.ChannelProxy, sites[0].Channel)

	// Only appcode projects have call sites.
	sites, err = llmCallSites(projecttype.Terraform, tree)
	require.NoError(t, err)
	assert.Nil(t, sites)

	sites, err = llmCallSites(projecttype.AppCode, nil)
	require.NoError(t, err)
	assert.Nil(t, sites)
}
