package runtime

import (
	"strings"
	"testing"
)

func TestFrpcConfigDefaultIsHTTPOver7000(t *testing.T) {
	cfg, url, err := frpcConfig(&Tunnel{ProxyName: "p1", CustomDomain: "abc-i.cloudgpu.app", ServerAddr: "1.2.3.4", Token: "x"}, 8080)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://abc-i.cloudgpu.app" {
		t.Fatalf("url=%s", url)
	}
	for _, want := range []string{"serverPort = 7000", `type = "http"`, `customDomains = ["abc-i.cloudgpu.app"]`, "localPort = 8080"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("missing %q in\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "wss") {
		t.Errorf("default must not switch transport:\n%s", cfg)
	}
}

func TestFrpcConfigWssAndTCP(t *testing.T) {
	cfg, url, err := frpcConfig(&Tunnel{ProxyName: "ssh1", ServerAddr: "cloudgpu.app", Token: "x", Protocol: "wss", Type: "tcp", RemotePort: 30022, PublicHost: "ssh.cloudgpu.app"}, 22)
	if err != nil {
		t.Fatal(err)
	}
	if url != "tcp://ssh.cloudgpu.app:30022" {
		t.Fatalf("url=%s", url)
	}
	for _, want := range []string{"serverPort = 443", `transport.protocol = "wss"`, `type = "tcp"`, "remotePort = 30022", "localPort = 22"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("missing %q in\n%s", want, cfg)
		}
	}
}

func TestFrpcConfigRejectsIncomplete(t *testing.T) {
	bad := []*Tunnel{
		{ProxyName: "p", ServerAddr: "a"},                                   // http 没域名
		{ProxyName: "p", ServerAddr: "a", Type: "tcp", RemotePort: 1},       // tcp 没 PublicHost
		{ProxyName: "p", ServerAddr: "a", CustomDomain: "d", Protocol: "x"}, // 未知协议
		{ProxyName: "p", ServerAddr: "a", CustomDomain: "d", Type: "udp"},   // 未知类型
	}
	for i, tn := range bad {
		if _, _, err := frpcConfig(tn, 1); err == nil {
			t.Errorf("case %d should fail", i)
		}
	}
}
