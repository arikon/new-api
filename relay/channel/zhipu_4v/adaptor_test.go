package zhipu_4v

import (
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesRequestURL(t *testing.T) {
	for _, tc := range []struct {
		baseURL string
		want    string
	}{
		{"glm-coding-plan-international", "https://api.z.ai/api/v1/responses"},
		{"glm-coding-plan", "https://open.bigmodel.cn/api/v1/responses"},
		{"", "https://open.bigmodel.cn/api/v1/responses"},
		{"https://proxy.example.com/prefix", "https://proxy.example.com/prefix/api/v1/responses"},
	} {
		t.Run(tc.baseURL, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: tc.baseURL},
				RelayMode:   relayconstant.RelayModeResponses,
				RelayFormat: types.RelayFormatOpenAIResponses,
			}
			got, err := (&Adaptor{}).GetRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
