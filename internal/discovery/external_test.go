package discovery

import (
	"encoding/base64"
	"fmt"
	"net"
	"polysync/internal/model"
	"testing"
	"time"

	"github.com/grandcat/zeroconf"
)

func TestExternalDiscoveryFoundLostAndValidation(t *testing.T) {
	s := NewExternal("self")
	d := model.NearbyDevice{ID: "peer", Name: "Phone", PublicKey: base64.RawStdEncoding.EncodeToString(make([]byte, 32)), Addresses: []string{"192.168.1.2:45123"}, Fingerprint: "untrusted"}
	if err := s.ReplaceExternal([]model.NearbyDevice{d}); err != nil {
		t.Fatal(err)
	}
	d.Addresses[0] = "mutated"
	s.mu.Lock()
	item := s.nearby["peer"]
	item.LastSeen = time.Now().Add(-time.Hour)
	s.nearby["peer"] = item
	s.mu.Unlock()
	devices := s.Nearby(map[string]bool{"peer": true})
	if len(devices) != 1 || !devices[0].Online || !devices[0].Paired || devices[0].Addresses[0] != "192.168.1.2:45123" || devices[0].Fingerprint != Fingerprint(d.PublicKey) {
		t.Fatalf("unexpected devices: %+v", devices)
	}
	for _, address := range []string{"attacker.example:80", "192.168.1.2:0", "0.0.0.0:45123", "224.0.0.251:5353"} {
		d.Addresses = []string{address}
		if err := s.ReplaceExternal([]model.NearbyDevice{d}); err == nil {
			t.Fatalf("accepted %s", address)
		}
	}
	if _, ok := s.Device("peer"); ok {
		t.Fatal("invalid peer kept stale discovery data alive")
	}
	if err := s.ReplaceExternal(nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Device("peer"); ok {
		t.Fatal("lost device retained")
	}
	s.Close()
}

func TestMDNSUpdatePrunesExpiredAndBoundsCapacity(t *testing.T) {
	s := &Service{deviceID: "self", nearby: make(map[string]model.NearbyDevice)}
	staleTime := time.Now().Add(-nearbyRetention - time.Minute)
	s.nearby["expired"] = model.NearbyDevice{ID: "expired", Name: "Old", PublicKey: "k", Addresses: []string{"192.168.1.9:45123"}, LastSeen: staleTime}
	for i := range maxNearbyDevices + 10 {
		entry := zeroconf.NewServiceEntry(fmt.Sprintf("inst-%d", i), serviceName, "local.")
		entry.Port = 45123
		entry.AddrIPv4 = []net.IP{net.IPv4(192, 168, byte(1+i/200), byte(2+i%200))}
		entry.Text = []string{fmt.Sprintf("id=peer-%03d", i), fmt.Sprintf("name=Peer %03d", i), "key=pubkey"}
		s.update(entry)
	}
	if _, ok := s.Device("expired"); ok {
		t.Fatal("expired mDNS peer was not pruned")
	}
	if len(s.nearby) > maxNearbyDevices {
		t.Fatalf("expected nearby map bounded to %d, got %d", maxNearbyDevices, len(s.nearby))
	}
}
