package ateclient

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ate "go.ate.dev/substrate/api/ateapi/v1"
)

func TestRouterPicksUpRotatedClientIdentity(t *testing.T) {
	for _, bundle := range []bool{false, true} {
		mode := "split files"
		if bundle {
			mode = "projected bundle"
		}
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			first, second, expired, roots := routerTestIdentities(t)
			router := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, r.TLS.PeerCertificates[0].SerialNumber.String())
			}))
			router.Config.ErrorLog = log.New(io.Discard, "", 0)
			router.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
			router.StartTLS()
			defer router.Close()

			options := Options{routerURL: router.URL, routerCA: filepath.Join(dir, "router-ca.pem")}
			writeRouterTestFile(t, options.routerCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: router.Certificate().Raw}))
			if bundle {
				options.routerClientBundle = filepath.Join(dir, "identity.pem")
			} else {
				options.routerCertificate = filepath.Join(dir, "tls.crt")
				options.routerPrivateKey = filepath.Join(dir, "tls.key")
			}
			install := func(identity routerTestIdentity) {
				t.Helper()
				if bundle {
					writeRouterTestFile(t, options.routerClientBundle, append(append([]byte(nil), identity.key...), identity.cert...))
					return
				}
				writeRouterTestFile(t, options.routerCertificate, identity.cert)
				writeRouterTestFile(t, options.routerPrivateKey, identity.key)
			}
			install(first)
			probe, err := options.newRouterProbe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(probe.client.CloseIdleConnections)
			request := func() (string, error) {
				probe.client.CloseIdleConnections()
				resp, err := probe.request(t.Context(), http.MethodGet, "/readyz", &ate.ObjectRef{Atespace: "test", Name: "worker"}, nil)
				if err != nil {
					return "", err
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				return string(body), err
			}
			checkSerial := func(serial string) {
				t.Helper()
				got, err := request()
				if err != nil || got != serial {
					t.Fatalf("fresh TLS connection client serial = %q, err = %v, want %q", got, err, serial)
				}
			}
			checkSerial("101")
			install(second)
			checkSerial("102")

			const sensitiveMarker = "test-private-key-material"
			if bundle {
				writeRouterTestFile(t, options.routerClientBundle, []byte(sensitiveMarker))
			} else {
				writeRouterTestFile(t, options.routerPrivateKey, first.key)
			}
			if _, err := request(); err == nil || strings.Contains(err.Error(), sensitiveMarker) {
				t.Fatalf("invalid replacement must fail the TLS handshake without logging PEM content: %v", err)
			}
			if _, err := options.newRouterProbe(); err == nil {
				t.Fatal("startup accepted invalid client identity")
			}

			install(expired)
			if _, err := request(); err == nil || !strings.Contains(err.Error(), "validity period") {
				t.Fatalf("expired identity must fail the handshake, got %v", err)
			}
			file := options.routerClientBundle
			if !bundle {
				file = options.routerCertificate
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if _, err := request(); err == nil {
				t.Fatal("missing identity must fail the handshake")
			}
			install(second)
			checkSerial("102")
		})
	}
}

func TestRouterRejectsAmbiguousClientIdentityOptions(t *testing.T) {
	options := Options{
		routerURL:          "https://router.example.test",
		routerCA:           "router-ca.pem",
		routerCertificate:  "tls.crt",
		routerClientBundle: "identity.pem",
	}
	if _, err := options.newRouterProbe(); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("combined identity options should be rejected, got %v", err)
	}
	options.routerClientBundle = ""
	if _, err := options.newRouterProbe(); err == nil || !strings.Contains(err.Error(), "both -router-cert and -router-key") {
		t.Fatalf("partial split identity should be rejected, got %v", err)
	}
}

type routerTestIdentity struct{ cert, key []byte }

func routerTestIdentities(t *testing.T) (first, second, expired routerTestIdentity, trust *x509.CertPool) {
	t.Helper()
	now := time.Now().UTC()
	caPublic, caPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		KeyUsage:  x509.KeyUsageCertSign,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPublic, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	trust = x509.NewCertPool()
	if !trust.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})) {
		t.Fatal("test signer certificate was not loaded")
	}
	issue := func(serial int64, notAfter time.Time) routerTestIdentity {
		t.Helper()
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			NotBefore:    now.Add(-time.Minute), NotAfter: notAfter,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
		}
		cert, err := x509.CreateCertificate(rand.Reader, leaf, ca, public, caPrivate)
		if err != nil {
			t.Fatal(err)
		}
		key, err := x509.MarshalPKCS8PrivateKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return routerTestIdentity{
			cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
			key:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
		}
	}
	return issue(101, now.Add(time.Minute)), issue(102, now.Add(time.Minute)), issue(103, now.Add(-time.Second)), trust
}

func writeRouterTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.CreateTemp(filepath.Dir(path), "projection-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("write test projection: %v, close: %v", writeErr, closeErr)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		t.Fatal(err)
	}
}
