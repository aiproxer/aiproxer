package capacity

import "testing"

func TestCapacityStableConfigIgnoresLoopbackPorts(t *testing.T) {
	t.Parallel()
	first := []byte("server:\n  address: \"127.0.0.1:41001\"\n    base_url: \"http://127.0.0.1:41002/v1\"\n")
	second := []byte("server:\n  address: \"127.0.0.1:52001\"\n    base_url: \"http://127.0.0.1:52002/v1\"\n")
	if string(capacityStableConfig(first)) != string(capacityStableConfig(second)) {
		t.Fatalf("loopback ports changed the stable config hash:\n%s\n%s", capacityStableConfig(first), capacityStableConfig(second))
	}
	changed := append(append([]byte(nil), first...), []byte("logging:\n  level: debug\n")...)
	if string(capacityStableConfig(first)) == string(capacityStableConfig(changed)) {
		t.Fatal("a real config change was normalized away")
	}
}
