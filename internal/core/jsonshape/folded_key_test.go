package jsonshape

import "testing"

func TestFoldedTopLevelKeyRequiresCompleteUnambiguousObject(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{}`, true},
		{`{"tools":[]}`, true},
		{`{"\u0074ools":[],"nested":{"Tools":1,"tools":2}}`, true},
		{`{"tools":[],"tools":[]}`, false},
		{`{"tools":[],"tool\u0073":[]}`, false},
		{`{"Tools":[]}`, false},
		{`{"tool\u017f":[]}`, false},
		{`{"toolſ":[]}`, false},
		{`[]`, false},
		{`null`, false},
		{`{"tools":[]`, false},
		{`{"tools":[]} {}`, false},
		{`{"tools":[],"later":tru}`, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			for _, path := range []string{"buffered", "streamed"} {
				scan := NewPreflightScanner(t.Context(), Limits{}, WithFoldedTopLevelKey("tools"), WithTrackedTopLevelSpans("model"))
				if path == "buffered" {
					_, _ = scan.ScanBuffered([]byte(tc.body), 2, true)
				} else {
					for i := range len(tc.body) {
						if scan.Feed([]byte(tc.body[i:i+1])) != nil {
							break
						}
					}
					if scan.TopLevelKeyUnambiguous() {
						t.Fatal("fact available before Finish")
					}
					_, _ = scan.Finish()
				}
				if got := scan.TopLevelKeyUnambiguous(); got != tc.valid {
					t.Fatalf("%s got %v want %v", path, got, tc.valid)
				}
			}
		})
	}
}
