package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var ErrUnauthorized = errors.New("registry credential was rejected")

func ReadPrivateFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open private file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1024*1024 {
		return nil, errors.New("private file must be regular, at most 1 MiB, and have owner-only permissions (chmod 600)")
	}
	return io.ReadAll(io.LimitReader(file, 1024*1024+1))
}

// Dial requires verified TLS. An optional private CA is appended to system roots;
// there is intentionally no certificate verification bypass for remote tests.
func Dial(ctx context.Context, origin, tokenFile, caFile string) (*websocket.Conn, Message, error) {
	var empty Message
	endpoint, err := url.Parse(origin)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, empty, errors.New("registry must be an HTTPS origin without credentials, query, or path")
	}
	data, err := ReadPrivateFile(tokenFile)
	if err != nil {
		return nil, empty, err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 32 || len(token) > 128 || strings.ContainsAny(token, " \t\r\n") {
		return nil, empty, errors.New("invalid test token file")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
	if caFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		ca, err := os.ReadFile(caFile)
		if err != nil {
			return nil, empty, fmt.Errorf("read registry CA: %w", err)
		}
		if !roots.AppendCertsFromPEM(ca) {
			return nil, empty, errors.New("registry CA file has no valid certificates")
		}
		tlsConfig.RootCAs = roots
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig, Proxy: http.ProxyFromEnvironment}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("registry redirects are disabled") }}
	defer transport.CloseIdleConnections()
	return dialBearer(ctx, endpoint, token, "/v1/probe/signal", client)
}

// DialAccess uses a short-lived credential from browser-approved authentication.
// Its caller supplies the same verified HTTPS client used for credential refresh.
func DialAccess(ctx context.Context, origin, token string, client *http.Client) (*websocket.Conn, Message, error) {
	endpoint, err := url.Parse(origin)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, Message{}, errors.New("invalid registry HTTPS origin")
	}
	if client == nil || len(token) < 32 || len(token) > 128 || strings.ContainsAny(token, " \t\r\n") {
		return nil, Message{}, errors.New("invalid registry credential")
	}
	// Bound the handshake with its context, without imposing an HTTP body
	// timeout on the upgraded WebSocket's entire lifetime.
	handshakeClient := *client
	handshakeClient.Timeout = 0
	return dialBearer(ctx, endpoint, token, "/v1/signal", &handshakeClient)
}
func dialBearer(ctx context.Context, endpoint *url.URL, token, path string, client *http.Client) (*websocket.Conn, Message, error) {
	var empty Message
	endpoint.Scheme = "wss"
	endpoint.Path = path
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, response, err := websocket.Dial(dialCtx, endpoint.String(), &websocket.DialOptions{HTTPClient: client, HTTPHeader: header})
	if err != nil {
		if response != nil {
			if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
				return nil, empty, ErrUnauthorized
			}
			return nil, empty, fmt.Errorf("registry refused connection (HTTP %d)", response.StatusCode)
		}
		return nil, empty, errors.New("cannot reach registry over verified TLS; check its address, CA certificate, and network access")
	}
	ws.SetReadLimit(MaxMessage)
	var ready Message
	if err := wsjson.Read(dialCtx, ws, &ready); err != nil {
		ws.CloseNow()
		return nil, empty, errors.New("registry did not send a ready message")
	}
	if ready.Version != Version || ready.Type != "ready" {
		ws.CloseNow()
		return nil, empty, errors.New("unsupported registry protocol")
	}
	return ws, ready, nil
}
