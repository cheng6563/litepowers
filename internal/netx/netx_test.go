package netx

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/cheng6563/litepowers/internal/config"
)

func TestDirectBypassesEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:30808")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:30808")

	client, err := NewHTTPClient(config.NetworkConfig{Direct: true, TimeoutSec: 5})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("期望 *http.Transport，实际 %T", client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("Direct=true 时必须禁用 Proxy（包括环境代理）")
	}

	envClient, err := NewHTTPClient(config.NetworkConfig{TimeoutSec: 5})
	if err != nil {
		t.Fatal(err)
	}
	envTr := envClient.Transport.(*http.Transport)
	reqURL, _ := url.Parse("https://api.tavily.com/search")
	proxyURL, err := envTr.Proxy(&http.Request{URL: reqURL})
	if err != nil || proxyURL == nil || proxyURL.Host != "127.0.0.1:30808" {
		t.Fatalf("留空代理时应回退系统环境代理，实际：%v, err=%v", proxyURL, err)
	}
}
