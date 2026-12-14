package jsoncodec_test

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func ExampleMarshal() {
	type config struct {
		Name    string `json:"name"`
		Retries int    `json:"retries"`
		Enabled bool   `json:"enabled"`
	}
	data, err := jsoncodec.Marshal(config{Name: "local", Retries: 2, Enabled: true})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(string(data))
	// Output: {"name":"local","retries":2,"enabled":true}
}

func ExampleUnmarshal() {
	var config struct {
		Name    string `json:"name"`
		Retries int    `json:"retries"`
	}
	if err := jsoncodec.Unmarshal([]byte(`{"name":"local","retries":2}`), &config); err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(config.Name, config.Retries)
	// Output: local 2
}

func ExampleAppendJSONString() {
	out := jsoncodec.AppendJSONString(nil, `a<b>&"c"`)
	fmt.Println(string(out))
	// Output: "a\u003cb\u003e\u0026\"c\""
}
