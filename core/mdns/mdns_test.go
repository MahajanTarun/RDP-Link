package mdns

import (
	"net"
	"reflect"
	"testing"
)

func TestReachablePrefersTheSharedNetwork(t *testing.T) {
	_, lan, _ := net.ParseCIDR("192.168.1.0/24")
	found := []Found{
		{"111111111", "172.17.0.1:8088"},
		{"111111111", "192.168.1.13:8088"},
		{"222222222", "10.0.0.5:8088"},
	}
	want := []Found{{"111111111", "192.168.1.13:8088"}, {"222222222", "10.0.0.5:8088"}}
	if got := reachable(found, []*net.IPNet{lan}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
