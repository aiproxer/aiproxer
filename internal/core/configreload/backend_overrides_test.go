package configreload_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"gopkg.in/yaml.v3"
)

func TestClassify_BackendOverridesIdentityRequiresRestart(t *testing.T) {
	local := ""
	shared := "backend_overrides: {scope: fleet, instance_id: slot-01}"
	for _, tc := range []struct {
		name, active, candidate string
		want                    []string
	}{
		{"local unchanged", local, local, nil},
		{"shared unchanged", shared, shared, nil},
		{"enable", local, shared, []string{"backend_overrides"}},
		{"disable", shared, local, []string{"backend_overrides"}},
		{"scope", shared, "backend_overrides: {scope: other, instance_id: slot-01}", []string{"backend_overrides.scope"}},
		{"instance", shared, "backend_overrides: {scope: fleet, instance_id: slot-02}", []string{"backend_overrides.instance_id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var active, candidate config.Config
			if err := yaml.Unmarshal([]byte(tc.active), &active); err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal([]byte(tc.candidate), &candidate); err != nil {
				t.Fatal(err)
			}
			changes, err := configreload.Classify(&active, &candidate)
			if tc.want == nil {
				if err != nil || len(changes) != 0 {
					t.Fatalf("unchanged identity: changes=%v err=%v", changes, err)
				}
				return
			}
			var restart *configreload.RestartRequiredError
			if !errors.As(err, &restart) || !reflect.DeepEqual(restart.RestartRequiredFields, tc.want) || restart.TotalBlocked != len(tc.want) || len(changes) != 0 {
				t.Fatalf("want restart paths %v, got changes=%v err=%v", tc.want, changes, err)
			}
		})
	}
}
