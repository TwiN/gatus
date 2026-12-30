package client

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestPingUsesCustomDNSResolver(t *testing.T) {
	t.Parallel()
	for _, protocol := range []string{"udp", "tcp"} {
		t.Run(protocol, func(t *testing.T) {
			var queries atomic.Int32
			server := &dns.Server{
				Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
					response := new(dns.Msg)
					response.SetReply(r)
					if r.Question[0].Name == "gatus-ping-test.invalid." {
						queries.Add(1)
						if r.Question[0].Qtype == dns.TypeA {
							response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{
								Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 1,
							}, A: net.IPv4(127, 0, 0, 1)}}
						} else if r.Question[0].Qtype == dns.TypeAAAA {
							response.Answer = []dns.RR{&dns.AAAA{Hdr: dns.RR_Header{
								Name: r.Question[0].Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 1,
							}, AAAA: net.IPv6loopback}}
						}
					} else {
						response.Rcode = dns.RcodeNameError
					}
					_ = w.WriteMsg(response)
				}),
			}
			var address string
			if protocol == "udp" {
				listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				server.PacketConn = listener
				address = listener.LocalAddr().String()
			} else {
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				server.Listener = listener
				address = listener.Addr().String()
			}
			started := make(chan struct{})
			server.NotifyStartedFunc = func() { close(started) }
			stopped := make(chan error, 1)
			go func() { stopped <- server.ActivateAndServe() }()
			select {
			case <-started:
			case err := <-stopped:
				t.Fatal(err)
			case <-time.After(time.Second):
				t.Fatal("DNS server failed to start")
			}
			t.Cleanup(func() {
				if err := server.Shutdown(); err != nil {
					t.Error(err)
				}
				if err := <-stopped; err != nil {
					t.Error(err)
				}
			})
			config := &Config{Timeout: time.Second, DNSResolver: protocol + "://" + address, Network: "ip4"}
			loopbackReachable, _ := Ping("127.0.0.1", config)
			if queries.Load() != 0 {
				t.Fatal("IP literal unexpectedly caused a DNS lookup")
			}
			connected, _ := Ping("gatus-ping-test.invalid", config)
			if queries.Load() == 0 {
				t.Fatal("ICMP probe did not query configured DNS server")
			}
			if loopbackReachable && !connected {
				t.Fatal("ICMP probe did not reach loopback IP returned by the configured DNS server")
			}
			for _, tc := range []struct{ network, want string }{
				{"ip4", "127.0.0.1"},
				{"ip6", "::1"},
			} {
				config.Network = tc.network
				got, err := resolvePingAddress("gatus-ping-test.invalid", config)
				if err != nil || got.String() != tc.want {
					t.Errorf("network %q: got IP %v, error %v; want %s", tc.network, got, err, tc.want)
				}
			}
			if _, err := resolvePingAddress("no-such-host.invalid", config); err == nil {
				t.Fatal("expected error for NXDOMAIN response")
			}
		})
	}
}
