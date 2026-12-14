package credpool_test

import (
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/pkg/credpool"
)

func ExamplePool_Acquire() {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	pool, err := credpool.New([]credpool.Credential{
		{ID: "primary", Secret: "sk-test-primary"},
		{ID: "secondary", Secret: "sk-test-secondary"},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	cred, err := pool.Acquire(now, nil)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(cred.ID)
	// Output: primary
}

func ExamplePool_Snapshot() {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	pool, err := credpool.New([]credpool.Credential{
		{ID: "primary", Secret: "sk-test-primary"},
		{ID: "secondary", Secret: "sk-test-secondary"},
		{ID: "tertiary", Secret: "sk-test-tertiary"},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	pool.MarkRateLimited("primary", now.Add(time.Minute))
	pool.MarkAuthInvalid("tertiary")
	for _, status := range pool.Snapshot(now) {
		fmt.Println(status.ID, status.State)
	}
	// Output:
	// primary cooldown
	// secondary usable
	// tertiary auth_invalid
}

func ExampleCooldownFromRetryAfter() {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	until, ok := credpool.CooldownFromRetryAfter("120", now)
	fmt.Println(ok, until.Format(time.RFC3339))
	// Output: true 2026-01-02T03:06:05Z
}
