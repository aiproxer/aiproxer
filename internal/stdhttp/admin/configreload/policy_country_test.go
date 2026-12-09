package configreload

import (
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
)

const countryBody = `{"url":"https://feed.invalid/list","mode":"geoip_hosts","refresh_interval":"1m","max_stale":"2m","countries":["ca"],"promotion_ttl":"30s"}`

func TestPolicyCountry_UnavailableIsNotInvalidOrPending(t *testing.T) {
	service, err := policyautomation.New(policyautomation.Inputs{ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() {}, Publish: func(policyautomation.Contributions) error { t.Error("unavailable source published"); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Close() }()
	h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, &policyCoord{serve: NewPolicyAutomationHandler(service)})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		strings.Replace(countryBody, `["ca"]`, `[]`, 1),
		strings.Replace(countryBody, `["ca"]`, `["ZZ"]`, 1),
		strings.Replace(countryBody, `"30s"`, `"0s"`, 1),
		strings.Replace(countryBody, `"30s"`, `"3m"`, 1),
		strings.Replace(countryBody, `"countries":["ca"]`, `"countries":["ca"],"countries":["ca"]`, 1),
		strings.Replace(countryBody, `"countries":["ca"]`, `"Countries":["ca"]`, 1),
		strings.Replace(countryBody, `["ca"]`, `null`, 1),
		strings.Replace(countryBody, `"30s"`, `30`, 1),
		strings.Replace(countryBody, `"geoip_hosts"`, `"reputation"`, 1),
		countryBody + ` {}`,
	} {
		policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/sources/country", body, 400)
	}
	policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/sources/country", countryBody, 503)
	if len(service.Snapshot().Sources) != 0 {
		t.Fatal("unavailable activation changed sources")
	}
}

type policyCountryPort struct{}

func (policyCountryPort) Ready() bool                                    { return true }
func (policyCountryPort) LookupCountry(netip.Addr) (string, bool, error) { return "CA", true, nil }

func TestPolicyCountry_StrictDTOAndActualPromotionDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: policyRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1\n"))}, nil
		})}
		service, err := policyautomation.New(policyautomation.Inputs{Country: policyCountryPort{}, ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() {}, Publish: func(policyautomation.Contributions) error { return nil }, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = service.Close() }()
		h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, &policyCoord{serve: NewPolicyAutomationHandler(service)})
		if err != nil {
			t.Fatal(err)
		}
		const route = PolicyAutomationPath + "/sources/country"
		w := policyCall(t, h, http.MethodPut, route, countryBody, 202)
		if !strings.Contains(w.Body.String(), `"countries":["CA"]`) || !strings.Contains(w.Body.String(), `"promotion_ttl":"30s"`) || !strings.Contains(w.Body.String(), `"status":"pending"`) {
			t.Fatalf("untruthful country DTO: %s", w.Body)
		}
		synctest.Wait()
		w = policyCall(t, h, http.MethodGet, route, "", 200)
		if !strings.Contains(w.Body.String(), `"promotions":[{"prefix":"198.51.100.1/32","expires_at":"2000-01-01T00:00:30Z"}]`) || !strings.Contains(w.Body.String(), `"fresh_until":"2000-01-01T00:02:00Z"`) {
			t.Fatalf("actual promotion deadline hidden or replaced by candidate freshness: %s", w.Body)
		}
	})
}
