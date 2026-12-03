package ateclient

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
)

func (o Options) loadRouterIdentity() (*tls.Certificate, error) {
	var certPEM, keyPEM []byte
	if o.routerClientBundle != "" {
		// Open the projection once so the key and chain are from the same generation.
		bundle, err := os.ReadFile(o.routerClientBundle)
		if err != nil {
			return nil, fmt.Errorf("read ATE Router client bundle: %w", err)
		}
		certPEM, keyPEM = bundle, bundle
	} else {
		var err error
		certPEM, err = os.ReadFile(o.routerCertificate)
		if err != nil {
			return nil, fmt.Errorf("read ATE Router client certificate: %w", err)
		}
		keyPEM, err = os.ReadFile(o.routerPrivateKey)
		if err != nil {
			return nil, fmt.Errorf("read ATE Router client private key: %w", err)
		}
	}
	identity, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, errors.New("ATE Router client identity requires a matching PEM certificate chain and private key")
	}
	leaf := identity.Leaf
	if leaf == nil {
		leaf, err = x509.ParseCertificate(identity.Certificate[0])
		if err != nil {
			return nil, errors.New("ATE Router client certificate could not be parsed")
		}
		identity.Leaf = leaf
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errors.New("ATE Router client certificate is outside its validity period")
	}
	if (len(leaf.ExtKeyUsage) != 0 || len(leaf.UnknownExtKeyUsage) != 0) &&
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) &&
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return nil, errors.New("ATE Router client certificate does not allow TLS client authentication")
	}
	return &identity, nil
}
