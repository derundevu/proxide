package dns_test

import (
	"context"
	"io"
	"net/url"
	"testing"
	"time"

	. "github.com/xtls/xray-core/app/dns"
	dns_feature "github.com/xtls/xray-core/app/dns/types"
	featureDNS "github.com/xtls/xray-core/app/dns/types"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/http2"
	"github.com/xtls/xray-core/common/net"
)

func TestDOHNameServer(t *testing.T) {
	endpoint, _ := loopbackDOH(t)
	server := NewDoHNameServer(endpoint, nil, false, false, false, 0, nil)
	requireLoopbackDNSQuery(t, server.QueryIP, featureDNS.IPOption{IPv4Enable: true, IPv6Enable: true})
}

func TestDOHNameServerWithCache(t *testing.T) {
	endpoint, requests := loopbackDOH(t)
	server := NewDoHNameServer(endpoint, nil, false, false, false, 0, nil)
	option := featureDNS.IPOption{IPv4Enable: true, IPv6Enable: true}
	requireLoopbackDNSQuery(t, server.QueryIP, option)
	before := requests.Load()
	requireLoopbackDNSQuery(t, server.QueryIP, option)
	if before != 2 || requests.Load() != before {
		t.Fatalf("DoH cache repeated wire queries: before=%d after=%d", before, requests.Load())
	}
}

func TestDOHNameServerWithIPv4Override(t *testing.T) {
	endpoint, _ := loopbackDOH(t)
	server := NewDoHNameServer(endpoint, nil, false, false, false, 0, nil)
	requireLoopbackDNSQuery(t, server.QueryIP, featureDNS.IPOption{IPv4Enable: true})
}

func TestDOHNameServerWithIPv6Override(t *testing.T) {
	endpoint, _ := loopbackDOH(t)
	server := NewDoHNameServer(endpoint, nil, false, false, false, 0, nil)
	requireLoopbackDNSQuery(t, server.QueryIP, featureDNS.IPOption{IPv6Enable: true})
}

func TestDOHNameServerChromium(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	common.Must(err)
	defer ln.Close()
	url, err := url.Parse("https+local://" + ln.Addr().String() + "/dns-query")
	common.Must(err)
	s := NewDoHNameServer(url, nil, true, false, false, 0, net.IP(nil)) // h2c, so the frames come in the clear
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	go s.QueryIP(ctx, "google.com", dns_feature.IPOption{IPv4Enable: true})
	conn, err := ln.Accept()
	common.Must(err)
	defer conn.Close()
	if _, err := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); err != nil {
		t.Fatal(err)
	}
	f, err := http2.NewFramer(nil, conn).ReadFrame()
	if s, ok := f.(*http2.SettingsFrame); !ok {
		t.Fatal(f, err)
	} else if v, _ := s.Value(http2.SettingInitialWindowSize); v != 6<<20 {
		t.Fatalf("INITIAL_WINDOW_SIZE %d, want 6 MiB like Chromium", v)
	}
}
