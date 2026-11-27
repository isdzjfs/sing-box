//go:build with_quic

package v2rayxhttp

import (
	"context"
	stdTLS "crypto/tls"
	"net/http"
	"runtime"
	"time"

	"github.com/sagernet/quic-go"
	"github.com/sagernet/quic-go/http3"
	boxTLS "github.com/sagernet/sing-box/common/tls"
	sQUIC "github.com/sagernet/sing-quic"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func newHTTP3RoundTripper(_ context.Context, dialer N.Dialer, serverAddr M.Socksaddr, tlsConfig boxTLS.Config, keepAlivePeriod time.Duration) (http.RoundTripper, error) {
	if tlsConfig == nil {
		return nil, E.New("xhttp HTTP/3 requires TLS")
	}
	tlsConfig = tlsConfig.Clone()
	if tlsConfig.ServerName() == "" && serverAddr.IsValid() {
		tlsConfig.SetServerName(serverAddr.AddrString())
	}
	tlsConfig.SetNextProtos([]string{http3.NextProtoH3})
	stdTLSConfig, err := tlsConfig.STDConfig()
	if err != nil {
		return nil, err
	}
	if keepAlivePeriod == 0 {
		keepAlivePeriod = 10 * time.Second
	} else if keepAlivePeriod < 0 {
		keepAlivePeriod = 0
	}
	quicConfig := &quic.Config{
		MaxIdleTimeout:          v2rayHTTPIdleTimeout,
		KeepAlivePeriod:         keepAlivePeriod,
		MaxIncomingStreams:      -1,
		DisablePathMTUDiscovery: runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin",
	}
	if handshakeTimeout := tlsConfig.HandshakeTimeout(); handshakeTimeout > 0 {
		quicConfig.HandshakeIdleTimeout = handshakeTimeout
	}
	return &http3.Transport{
		TLSClientConfig: stdTLSConfig,
		QUICConfig:      quicConfig,
		Dial: func(ctx context.Context, _ string, _ *stdTLS.Config, quicConfig *quic.Config) (*quic.Conn, error) {
			conn, err := dialer.DialContext(ctx, N.NetworkUDP, serverAddr)
			if err != nil {
				return nil, err
			}
			quicConn, err := sQUIC.DialEarly(ctx, conn, tlsConfig, quicConfig)
			if err != nil {
				conn.Close()
				return nil, err
			}
			// The connected UDP socket belongs to this transport until QUIC exits.
			go func() {
				<-quicConn.Context().Done()
				conn.Close()
			}()
			return quicConn, nil
		},
	}, nil
}
