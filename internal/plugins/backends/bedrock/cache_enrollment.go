package bedrock

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

const sonnet46USProfile = "us.anthropic.claude-sonnet-4-6"

// ValidateCacheSystemPrefixTTL validates the optional Converse system-prefix policy.
func ValidateCacheSystemPrefixTTL(ttl string) error {
	switch ttl {
	case "", "5m", "1h":
		return nil
	default:
		return fmt.Errorf("bedrock: cache_system_prefix_ttl must be 5m or 1h")
	}
}

func systemPrefixCacheTTL(cfg Config) string {
	// The AWS model card identifies this exact US system inference profile;
	// a bare model, application profile or custom endpoint is not evidence.
	region := strings.TrimSpace(cfg.Region)
	if strings.TrimSpace(cfg.BaseEndpoint) != "" || (region != "" && region != "us-east-1") {
		return ""
	}
	return cfg.CacheSystemPrefixTTL
}

func enrollSystemPrefix(in *bedrockruntime.ConverseStreamInput, messages []aipapi.Message, ttl string) {
	if ttl == "" || *in.ModelId != sonnet46USProfile || len(in.System) == 0 {
		return
	}
	// Bedrock's serializer gathers system messages at the front. Do not
	// enroll a prefix that would pull later system turns into the checkpoint.
	seenConversation := false
	for _, m := range messages {
		if m.Role == aipapi.RoleSystem {
			if seenConversation {
				return
			}
		} else {
			seenConversation = true
		}
	}
	point := types.CachePointBlock{Type: types.CachePointTypeDefault}
	if ttl == "1h" {
		point.Ttl = types.CacheTTLOneHour
	}
	// Omit ttl for AWS's default five minutes. AWS ignores checkpoints below
	// this model's 1,024-token minimum without rejecting the request.
	in.System = append(in.System, &types.SystemContentBlockMemberCachePoint{Value: point})
}
