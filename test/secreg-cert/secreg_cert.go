package main

/*
 * A certificate helper for the security regression suite. Given a CA and one
 * of the certificates it signed, it writes a copy of that certificate whose
 * signed body is byte for byte the one the CA signed, but whose own encoding,
 * and so its fingerprint, is different. The copy carries the equivalent
 * ECDSA signature (r, n-s), which verifies against the same CA, so the suite
 * can assert how the daemon identifies a CA-issued certificate.
 *
 * Usage: secreg-cert <ca.crt> <cert.crt> <out.crt>
 * Prints the original and the new fingerprint.
 */

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"

	localtls "github.com/lxc/incus/v7/shared/tls"
)

// rawCertificate is an X.509 certificate with its signed body kept as received.
type rawCertificate struct {
	TBSCertificate     asn1.RawValue
	SignatureAlgorithm asn1.RawValue
	SignatureValue     asn1.BitString
}

// ecdsaSignature is the ASN.1 form of an ECDSA signature.
type ecdsaSignature struct {
	R *big.Int
	S *big.Int
}

func main() {
	err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// readCertificate parses the first certificate in a PEM file.
func readCertificate(path string) (*x509.Certificate, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	block, _ := pem.Decode(content)
	if block == nil {
		return nil, fmt.Errorf("%s holds no PEM block", path)
	}

	return x509.ParseCertificate(block.Bytes)
}

func run(args []string) error {
	if len(args) != 3 {
		return errors.New("usage: secreg-cert <ca.crt> <cert.crt> <out.crt>")
	}

	ca, err := readCertificate(args[0])
	if err != nil {
		return err
	}

	cert, err := readCertificate(args[1])
	if err != nil {
		return err
	}

	pubKey, ok := ca.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("the CA key isn't an ECDSA one")
	}

	// Take the certificate apart, keeping the signed body as it is.
	var raw rawCertificate

	_, err = asn1.Unmarshal(cert.Raw, &raw)
	if err != nil {
		return err
	}

	var signature ecdsaSignature

	_, err = asn1.Unmarshal(raw.SignatureValue.Bytes, &signature)
	if err != nil {
		return err
	}

	// Put it back together with the equivalent signature.
	signature.S = new(big.Int).Sub(pubKey.Curve.Params().N, signature.S)

	reEncoded, err := asn1.Marshal(signature)
	if err != nil {
		return err
	}

	raw.SignatureValue = asn1.BitString{Bytes: reEncoded, BitLength: len(reEncoded) * 8}

	der, err := asn1.Marshal(raw)
	if err != nil {
		return err
	}

	// Check the copy is what the suite expects before handing it over.
	newCert, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}

	if !bytes.Equal(newCert.RawTBSCertificate, cert.RawTBSCertificate) {
		return errors.New("the copy doesn't carry the signed body of the original")
	}

	err = newCert.CheckSignatureFrom(ca)
	if err != nil {
		return fmt.Errorf("the copy isn't signed by the CA: %w", err)
	}

	if localtls.CertFingerprint(newCert) == localtls.CertFingerprint(cert) {
		return errors.New("the copy has the fingerprint of the original")
	}

	err = os.WriteFile(args[2], pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	if err != nil {
		return err
	}

	fmt.Printf("%s %s\n", localtls.CertFingerprint(cert), localtls.CertFingerprint(newCert))

	return nil
}
