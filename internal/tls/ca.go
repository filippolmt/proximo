package tls

import (
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"time"
)

// ErrCADamaged reports local CA files that hold no working CA: nothing can be
// issued with them, and only `proximo install` replaces them.
var ErrCADamaged = errors.New("the local CA is damaged")

// CheckCA reports what is wrong with the local CA: fs.ErrNotExist when there is
// none, ErrCADamaged when its files hold no working one or only half is there, and
// any other error when they cannot be read, which says nothing about the CA. It
// creates nothing.
func CheckCA() error {
	certPath, err := locate(caCertName)
	if err != nil {
		return err
	}
	keyPath, err := locate(caKeyName)
	if err != nil {
		return err
	}
	_, _, err = LoadCA(certPath, keyPath)
	var unread *fs.PathError
	switch {
	case err == nil:
		return nil
	case !fileExists(certPath) && !fileExists(keyPath):
		return fs.ErrNotExist
	case errors.As(err, &unread) && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return fmt.Errorf("%w: %v", ErrCADamaged, err)
}

// EnsureCA generates a local CA on first use and reuses an existing one on
// subsequent runs. A damaged one is replaced; one that cannot be read is an
// error, since it may still be good. It returns the CA certificate and key file
// paths.
func EnsureCA() (certPath, keyPath string, err error) {
	certPath, err = CACertPath()
	if err != nil {
		return "", "", err
	}
	keyPath, err = CAKeyPath()
	if err != nil {
		return "", "", err
	}
	switch err := CheckCA(); {
	case err == nil:
		return certPath, keyPath, nil
	case errors.Is(err, ErrCADamaged):
		fmt.Fprintf(os.Stderr, "proximo: warning: %v; generating a new one\n", err)
	case !errors.Is(err, fs.ErrNotExist):
		return "", "", err
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		Subject: pkix.Name{
			CommonName:   caCommonName,
			Organization: []string{"proximo local development"},
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	if err := issue(tmpl, nil, nil, certPath, keyPath); err != nil {
		return "", "", err
	}
	return certPath, keyPath, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	return rand.Int(rand.Reader, limit)
}
