//go:build with_quic

package v2rayxhttp

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	boxTLS "github.com/sagernet/sing-box/common/tls"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"
)

func TestXHTTPHTTP3DialUsesDynamicECHResolver(t *testing.T) {
	ctx := service.ContextWithDefaultRegistry(t.Context())
	service.MustRegister[adapter.DNSTransportManager](ctx, dns.NewTransportManager(dns.NewTransportRegistry(), nil, ""))
	tlsConfig, err := boxTLS.NewClientWithOptions(boxTLS.ClientOptions{
		Context:        ctx,
		Options:        option.OutboundTLSOptions{Enabled: true, ServerName: "download.example", ECH: &option.OutboundECHOptions{Enabled: true}},
		DomainResolver: &option.DomainResolveOptions{Server: "download-dns"},
	})
	require.NoError(t, err)
	listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	transport, err := newHTTP3RoundTripper(ctx, N.SystemDialer, M.ParseSocksaddr(listener.LocalAddr().String()), tlsConfig, 0)
	require.NoError(t, err)
	defer transport.(io.Closer).Close()
	requestCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "https://download.example/", nil)
	require.NoError(t, err)
	_, err = transport.RoundTrip(request)
	require.ErrorContains(t, err, "domain resolver not found: download-dns")
}
