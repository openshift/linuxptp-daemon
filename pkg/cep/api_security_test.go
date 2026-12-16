package cep

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/auth"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
)

const (
	testCallbackTimeout  = 2 * time.Second
	testEventWaitTimeout = 2 * time.Second
	testRequestTimeout   = 5 * time.Second
)

func securityTestConfig(t *testing.T) *auth.Config {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	cert.DNSNames = []string{"ptp-event-publisher-service-worker-a.openshift-ptp.svc.cluster.local"}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	tokenPath := filepath.Join(dir, "token")
	for path, data := range map[string][]byte{certPath: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPath: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), tokenPath: []byte("first")} {
		if writeErr := os.WriteFile(path, data, 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	cfg := &auth.Config{ServerConfig: &auth.ServerConfig{EnableMTLS: true, EnableOAuth: true, CACertPath: certPath, ServerCertPath: certPath, ServerKeyPath: keyPath, ServiceAccountToken: tokenPath}, ClientCertPath: certPath, ClientKeyPath: keyPath, AllowedCallbackHosts: []string{"127.0.0.1"}}
	return cfg
}

// TestNodeServingHostnameVerification checks that a client accepts the serving
// certificate for its target node and rejects it when configured for another node.
func TestNodeServingHostnameVerification(t *testing.T) {
	cfg := securityTestConfig(t)
	serverTLS, err := cfg.CreateServerTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(204)
	}))
	server.TLS = serverTLS
	server.StartTLS()
	defer server.Close()
	for _, node := range []string{"worker-a", "worker-b"} {
		clientTLS, tlsErr := cfg.CreateTLSConfig()
		if tlsErr != nil {
			t.Fatal(tlsErr)
		}
		clientTLS.ServerName = "ptp-event-publisher-service-" + node + ".openshift-ptp.svc.cluster.local"
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}}
		resp, requestErr := client.Get(server.URL)
		if resp != nil {
			resp.Body.Close()
		}
		client.CloseIdleConnections()
		if node == "worker-a" && requestErr != nil {
			t.Fatalf("matching node: %v", requestErr)
		}
		if node == "worker-b" && requestErr == nil {
			t.Fatal("accepted another node's serving certificate")
		}
	}
}

// TestSecureSubscribePullPush exercises subscription creation, CurrentState,
// the initial notification, and a later event push over real loopback TLS.
// It also checks credential enforcement on the publisher routes.
func TestSecureSubscribePullPush(t *testing.T) {
	cfg := securityTestConfig(t)
	cfg.RequiredAudiences = []string{"event-api"}
	if writeErr := os.WriteFile(cfg.ServiceAccountToken, []byte("test-token"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	security, writer, err := auth.NewSecurity(cfg, testValidator{true}, testCallbackTimeout)
	if err != nil {
		t.Fatal(err)
	}
	pushes := make(chan []byte, 2)
	callback := httptest.NewUnstartedServer(security.Protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Error(readErr)
		}
		pushes <- body
		w.WriteHeader(http.StatusNoContent)
	})))
	callback.TLS = security.TLS.Clone()
	callback.StartTLS()
	defer callback.Close()
	store, err := NewDiskStore(filepath.Join(t.TempDir(), "subscriptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cache := NewEventCache("worker-0")
	ps := NewPubSub(store, writer)
	proxy := NewCloudEventProxy(cache, ps, "worker-0", "https://publisher.example:9043")
	proxy.Security = security
	api := httptest.NewUnstartedServer(proxy.Handler())
	api.TLS = security.TLS.Clone()
	api.StartTLS()
	defer api.Close()
	message := ipc.Message{Version: ipc.Version, Type: ipc.TypePTPState, Profile: "test", IFace: "eth0", Values: ipc.StateValue{State: ipc.StateLocked}}
	cache.Update(message)
	const resource = "/cluster/node/worker-0/sync/ptp-status/lock-state"
	client, err := auth.NewAuthenticatedClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(subscriptionRequest{EndpointURI: callback.URL + "/event", Resource: resource})
	response, err := client.Post(api.URL+apiBase+"subscriptions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 201 {
		t.Fatalf("subscribe HTTP %d", response.StatusCode)
	}
	checkPush := func() {
		t.Helper()
		select {
		case data := <-pushes:
			if !strings.Contains(string(data), resource) {
				t.Fatalf("unexpected event: %s", data)
			}
		case <-time.After(testEventWaitTimeout):
			t.Fatal("no authenticated notification received")
		}
	}
	checkPush()
	response, err = client.Get(api.URL + apiBase + strings.TrimPrefix(resource, "/") + "/CurrentState")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("pull HTTP %d", response.StatusCode)
	}
	message.Values = ipc.StateValue{State: ipc.StateFreerun}
	updated := cache.Update(message)
	if updated == nil {
		t.Fatal("missing updated event")
	}
	ps.Publish(updated)
	checkPush()

	// Fresh, hostname-verified TLS connections must enforce both credentials
	// even though the API and callback listeners are on loopback.
	for _, tc := range []struct {
		name, method, path, authorization string
		cert                              bool
		want                              int
	}{
		{"anonymous", http.MethodGet, "subscriptions", "", false, 401},
		{"token only", http.MethodGet, "subscriptions", "Bearer test-token", false, 401},
		{"certificate only", http.MethodGet, "subscriptions", "", true, 401},
		{"invalid token", http.MethodGet, "subscriptions", "Bearer invalid", true, 401},
		{"authenticated discovery", http.MethodGet, "publishers", "Bearer test-token", true, 200},
		{"lowercase bearer", http.MethodGet, "publishers", "bearer test-token", true, 200},
		{"uppercase bearer", http.MethodGet, "publishers", "BEARER test-token", true, 200},
		{"wrong scheme", http.MethodGet, "publishers", "Basic test-token", true, 401},
		{"health", http.MethodGet, "health", "", false, 200},
		{"health POST anonymous", http.MethodPost, "health", "", false, 405},
		{"health POST authenticated", http.MethodPost, "health", "Bearer test-token", true, 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tlsConfig, tlsErr := cfg.CreateTLSConfig()
			if tlsErr != nil {
				t.Fatal(tlsErr)
			}
			if !tc.cert {
				tlsConfig.Certificates = nil
			}
			testClient := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}, Timeout: testRequestTimeout}
			defer testClient.CloseIdleConnections()
			request, requestErr := http.NewRequest(tc.method, api.URL+apiBase+tc.path, nil)
			if requestErr != nil {
				t.Fatal(requestErr)
			}
			if tc.authorization != "" {
				request.Header.Set("Authorization", tc.authorization)
			}
			testResponse, requestErr := testClient.Do(request)
			if requestErr != nil {
				t.Fatal(requestErr)
			}
			defer testResponse.Body.Close()
			if testResponse.StatusCode != tc.want {
				t.Fatalf("got HTTP %d want %d", testResponse.StatusCode, tc.want)
			}
		})
	}
}

type testValidator struct{ accepted bool }

func (v testValidator) ValidateToken(_ context.Context, token string, audiences []string) (*auth.TokenInfo, error) {
	if !v.accepted || token != "test-token" || len(audiences) != 1 || audiences[0] != "event-api" {
		return nil, fmt.Errorf("rejected")
	}
	return &auth.TokenInfo{Username: "consumer"}, nil
}

// TestAuthenticationExceptions checks that only the exact GET health route
// succeeds without credentials, for both remote and loopback callers.
func TestAuthenticationExceptions(t *testing.T) {
	s := &auth.Security{Config: &auth.Config{ServerConfig: &auth.ServerConfig{EnableMTLS: true, EnableOAuth: true}}}
	handler := (&CloudEventProxy{Security: s}).Handler()
	for _, remote := range []string{"192.0.2.1:1234", "127.0.0.1:1234", "[::1]:1234"} {
		for _, tc := range []struct {
			method, path string
			want         int
		}{
			{http.MethodGet, "health", 200},
			{http.MethodHead, "health", 405},
			{http.MethodPost, "health", 405},
			{http.MethodGet, "subscriptions", 401},
			{http.MethodGet, "health/extra", 401},
			{http.MethodGet, "health/", 401},
		} {
			t.Run(remote+"/"+tc.method+"/"+tc.path, func(t *testing.T) {
				r := httptest.NewRequest(tc.method, apiBase+tc.path, nil)
				r.RemoteAddr = remote
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != tc.want {
					t.Fatalf("got %d want %d", w.Code, tc.want)
				}
			})
		}
	}
}

// TestNativeRouteBoundary checks that legacy registration, event injection, and
// debug operations stay unavailable with security enabled or disabled.
func TestNativeRouteBoundary(t *testing.T) {
	for _, secured := range []bool{false, true} {
		store, err := NewDiskStore(filepath.Join(t.TempDir(), "subscriptions.json"))
		if err != nil {
			t.Fatal(err)
		}
		ps := NewPubSub(store, func(string) io.Writer {
			t.Error("unsupported operation attempted a callback")
			return io.Discard
		})
		proxy := NewCloudEventProxy(NewEventCache("worker-0"), ps, "worker-0", "https://publisher.example:9043")
		proxy.Security = &auth.Security{Config: &auth.Config{ServerConfig: &auth.ServerConfig{EnableMTLS: secured, EnableOAuth: secured, RequiredAudiences: []string{"event-api"}}}, Validator: testValidator{true}}
		for _, tc := range []struct {
			method, path string
			want         int
		}{
			{http.MethodGet, "health", 200},
			{http.MethodPost, "health", 405},
			{http.MethodHead, "health", 405},
			{http.MethodGet, "publishers", 200},
			{http.MethodPost, "publishers", 405},
			{http.MethodDelete, "publishers", 405},
			{http.MethodGet, "publishers/id", 404},
			{http.MethodDelete, "publishers/id", 405},
			{http.MethodPut, "subscriptions/status/id", 405},
			{http.MethodPost, "create/event", 405},
			{http.MethodPost, "log", 405},
			{http.MethodPost, "dummy", 405},
			{http.MethodPost, "dummy2", 405},
		} {
			t.Run(fmt.Sprintf("secured=%t/%s/%s", secured, tc.method, tc.path), func(t *testing.T) {
				r := httptest.NewRequest(tc.method, apiBase+tc.path, nil)
				r.RemoteAddr = "127.0.0.1:1234"
				r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
				r.Header.Set("Authorization", "Bearer test-token")
				w := httptest.NewRecorder()
				proxy.Handler().ServeHTTP(w, r)
				if w.Code != tc.want {
					t.Fatalf("got %d want %d", w.Code, tc.want)
				}
				if tc.path == "health" && tc.want == 405 && w.Header().Get("Allow") != http.MethodGet {
					t.Fatal("health must advertise GET as its only allowed method")
				}
			})
		}
	}
}
