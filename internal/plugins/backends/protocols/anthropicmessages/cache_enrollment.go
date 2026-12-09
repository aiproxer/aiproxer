package anthropicmessages

import (
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func validateCacheEnrollment(mode, ttl string) error {
	mode = strings.TrimSpace(mode)
	if mode == "" || mode == "disabled" {
		if strings.TrimSpace(ttl) != "" {
			return fmt.Errorf("anthropic: cache ttl requires automatic enrollment")
		}
		return nil
	}
	if mode != "automatic" {
		return fmt.Errorf("anthropic: unsupported cache enrollment %q", mode)
	}
	if ttl != "5m" && ttl != "1h" {
		return fmt.Errorf("anthropic: cache ttl must be 5m or 1h")
	}
	return nil
}

func cacheControlParam(ttl aipapi.AutomaticCacheTTL) (anthropic.CacheControlEphemeralParam, error) {
	param := anthropic.NewCacheControlEphemeralParam()
	switch ttl {
	case aipapi.AutomaticCacheTTLDefault:
	case aipapi.AutomaticCacheTTL5m:
		param.TTL = anthropic.CacheControlEphemeralTTLTTL5m
	case aipapi.AutomaticCacheTTL1h:
		param.TTL = anthropic.CacheControlEphemeralTTLTTL1h
	default:
		return anthropic.CacheControlEphemeralParam{}, fmt.Errorf("anthropic: unsupported automatic cache ttl")
	}
	return param, nil
}

// prepareCacheControl resolves the single top-level directive before either
// send branch. A client carrier wins over operator enrollment; operator
// enrollment remains the fallback only when no carrier is present.
func prepareCacheControl(params *anthropic.MessageNewParams, cfg Config, call aipapi.Call) error {
	anchors, orderedPresent, err := call.OrderedCacheBreakpoints()
	if err != nil {
		return fmt.Errorf("anthropic: ordered cache breakpoints: %w", err)
	}
	expectedExplicit := -1
	if orderedPresent {
		if !cfg.SupportsClientOrderedCacheBreakpoints {
			return fmt.Errorf("anthropic: client ordered cache breakpoints are not supported by this adapter")
		}
		expectedExplicit = len(anchors)
	}
	ttl, present, err := call.AutomaticCacheControl()
	if err != nil {
		return fmt.Errorf("anthropic: automatic cache control: %w", err)
	}
	if present {
		if !cfg.SupportsClientAutomaticCacheControl {
			return fmt.Errorf("anthropic: client automatic cache control is not supported by this adapter")
		}
		param, err := cacheControlParam(ttl)
		if err != nil {
			return err
		}
		params.CacheControl = param
		return validateFinalCacheLayout(*params, expectedExplicit)
	}
	if orderedPresent || strings.TrimSpace(cfg.CacheEnrollment) != "automatic" {
		// An admitted ordered semantic owns the top-level slot decision; the
		// operator fallback must not add a conflicting marker. When the carrier
		// was stripped, prior operator behavior remains.
		return validateFinalCacheLayout(*params, expectedExplicit)
	}
	param, err := cacheControlParam(aipapi.AutomaticCacheTTL(strings.TrimSpace(cfg.CacheTTL)))
	if err != nil {
		return err
	}
	params.CacheControl = param
	return validateFinalCacheLayout(*params, expectedExplicit)
}

func cacheTTLFromParam(param anthropic.CacheControlEphemeralParam) (aipapi.AutomaticCacheTTL, bool) {
	if param.Type != "ephemeral" {
		return "", false
	}
	switch param.TTL {
	case "":
		return aipapi.AutomaticCacheTTLDefault, true
	case anthropic.CacheControlEphemeralTTLTTL5m:
		return aipapi.AutomaticCacheTTL5m, true
	case anthropic.CacheControlEphemeralTTLTTL1h:
		return aipapi.AutomaticCacheTTL1h, true
	default:
		return "", false
	}
}

// cacheTTLDuration supplies the provider-default lifetime for expiry only.
// The wire snapshot keeps an omitted TTL omitted.
func cacheTTLDuration(ttl aipapi.AutomaticCacheTTL) string {
	if ttl == aipapi.AutomaticCacheTTL1h {
		return "1h"
	}
	return "5m"
}
