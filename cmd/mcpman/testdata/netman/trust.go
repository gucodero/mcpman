package main

import (
	"crypto/x509"
	"os"
)

func init() {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(os.Getenv("TEST_ISSUER_CERT"))) {
		panic("invalid fixture issuer certificate")
	}
	x509.SetFallbackRoots(roots)
}
