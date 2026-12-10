package aipruntime_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipruntime"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"gopkg.in/yaml.v3"
)

func TestBuild_FeatureFactoriesCompileStartupAndReload(t *testing.T) {
	t.Parallel()
	const standard = "    - id: submit-noop\n      enabled: true\n      config: {}"
	body := mustReadFile(t, repoConfigPath(t))
	if !strings.Contains(body, standard) {
		t.Fatal("config fixture is missing the enabled submit-noop feature")
	}
	body = strings.Replace(body, standard, standard+`
    - id: embedding-test
      enabled: true
      config: {value: startup}`, 1)
	dir := t.TempDir()
	path := writeAtomicConfig(t, dir, "cfg.yaml", body)
	var compiled []string
	build := func(n yaml.Node) (feature.FeatureBundle, error) {
		var cfg struct{ Value string }
		if err := n.Decode(&cfg); err != nil {
			return feature.FeatureBundle{}, err
		}
		compiled = append(compiled, cfg.Value)
		return feature.FeatureBundle{}, nil
	}
	features := []aipruntime.Feature{{ID: " embedding-test ", Build: build}}
	rt, err := aipruntime.Build(t.Context(), aipruntime.Options{ConfigPath: path, Features: features})
	if err != nil {
		t.Fatalf("Build with caller feature enabled: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	if !slices.Equal(compiled, []string{"startup"}) {
		t.Fatalf("startup factory inputs = %q, want [startup]", compiled)
	}
	features[0] = aipruntime.Feature{}
	body = strings.Replace(body, "value: startup", "value: reloaded", 1)
	writeAtomicConfig(t, dir, "cfg.yaml", body)
	trigger := aipruntime.ReloadTrigger{Kind: aipruntime.TriggerAPI, SafeActor: "test"}
	if res := rt.Reload(t.Context(), trigger); res.Category != aipruntime.ResultPublished {
		t.Fatalf("reload with caller feature enabled = %+v, want published", res)
	}
	if !slices.Equal(compiled, []string{"startup", "reloaded"}) {
		t.Fatalf("factory inputs after reload = %q, want [startup reloaded]", compiled)
	}

	invalidStandard := strings.Replace(standard, "{}", "{order: -1}", 1)
	writeAtomicConfig(t, dir, "cfg.yaml", strings.Replace(body, standard, invalidStandard, 1))
	res := rt.Reload(t.Context(), trigger)
	if res.Category != aipruntime.ResultPreparationFailed || rt.ReloadStatus().ActiveGeneration != 2 {
		t.Fatalf("invalid standard feature reload = %+v, active = %d; want preparation failure, generation 2 retained", res, rt.ReloadStatus().ActiveGeneration)
	}
}

func TestBuild_RejectsInvalidFeatureFactories(t *testing.T) {
	t.Parallel()
	build := func(yaml.Node) (feature.FeatureBundle, error) { return feature.FeatureBundle{}, nil }
	for _, tc := range []struct {
		name     string
		features []aipruntime.Feature
		want     string
	}{
		{"nil factory", []aipruntime.Feature{{ID: "unused"}}, "nil build"},
		{"blank ID", []aipruntime.Feature{{ID: " \t\n", Build: build}}, "blank ID"},
		{"duplicate caller ID", []aipruntime.Feature{{ID: "unused", Build: build}, {ID: "unused", Build: build}}, "duplicate feature registration: unused"},
		{"standard ID", []aipruntime.Feature{{ID: "submit-noop", Build: build}}, "registry setup: pluginreg: duplicate feature registration: submit-noop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := aipruntime.Build(t.Context(), aipruntime.Options{ConfigPath: repoConfigPath(t), Features: tc.features})
			if rt != nil {
				_ = rt.Close(context.Background())
			}
			if rt != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build returned runtime=%t, err=%v; want no runtime and error containing %q", rt != nil, err, tc.want)
			}
		})
	}
}
