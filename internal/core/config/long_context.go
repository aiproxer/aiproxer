package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type LongContextBoundary string

const (
	LongContextAbove     LongContextBoundary = "above"
	LongContextAtOrAbove LongContextBoundary = "at_or_above"
	LongContextAmbiguous LongContextBoundary = "ambiguous"
)

type LongContextConfig struct {
	Rules []LongContextRule `yaml:"rules"`
}

type LongContextRule struct {
	ID       string              `yaml:"id"`
	Backend  string              `yaml:"backend"`
	Model    string              `yaml:"model"`
	Tokens   int                 `yaml:"tokens"`
	Boundary LongContextBoundary `yaml:"boundary"`
	Source   LongContextSource   `yaml:"source"`
}

type LongContextSource struct {
	URL            string `yaml:"url"`
	RetrievedOn    string `yaml:"retrieved_on"`
	EffectiveModel string `yaml:"effective_model"`
}

var longContextRuleID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func (cfg LongContextConfig) Validate() error {
	const path = "observability.metrics.long_context.rules"
	if len(cfg.Rules) > 128 {
		return fmt.Errorf("%s: at most 128 rules are allowed", path)
	}
	ids := make(map[string]bool, len(cfg.Rules))
	routes := make(map[[2]string]bool, len(cfg.Rules))
	for i, rule := range cfg.Rules {
		field := fmt.Sprintf("%s[%d]", path, i)
		if !longContextRuleID.MatchString(rule.ID) || ids[rule.ID] {
			return fmt.Errorf("%s.id: must be unique and contain 1–64 ASCII letters, digits, underscores or hyphens", field)
		}
		for _, ident := range []string{rule.Backend, rule.Model, rule.Source.EffectiveModel} {
			if ident == "" || ident != strings.TrimSpace(ident) {
				return fmt.Errorf("%s: backend, model and source.effective_model must be nonempty exact identifiers", field)
			}
		}
		route := [2]string{rule.Backend, rule.Model}
		if routes[route] {
			return fmt.Errorf("%s: duplicate backend/model pair", field)
		}
		if rule.Tokens <= 0 {
			return fmt.Errorf("%s.tokens: must be positive", field)
		}
		switch rule.Boundary {
		case LongContextAbove, LongContextAtOrAbove, LongContextAmbiguous:
		default:
			return fmt.Errorf("%s.boundary: must be above, at_or_above or ambiguous", field)
		}
		u, err := url.Parse(rule.Source.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return fmt.Errorf("%s.source.url: must be an HTTPS URL without user information", field)
		}
		if _, err := time.Parse(time.DateOnly, rule.Source.RetrievedOn); err != nil {
			return fmt.Errorf("%s.source.retrieved_on: must be a YYYY-MM-DD date", field)
		}
		ids[rule.ID], routes[route] = true, true
	}
	return nil
}
