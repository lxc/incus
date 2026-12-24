package cliconfig

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	localtls "github.com/lxc/incus/v7/shared/tls"
)

// agentCertFile is the certificate matching the key held by the SSH agent.
const agentCertFile = "agent.crt"

// sshAgentSigner signs through a key held by the SSH agent.
type sshAgentSigner struct {
	key ssh.PublicKey
	pub crypto.PublicKey
}

// Public returns the public key.
func (s *sshAgentSigner) Public() crypto.PublicKey {
	return s.pub
}

// Sign only handles full messages as the agent does the hashing itself.
func (s *sshAgentSigner) Sign(rand io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	_, ok := s.pub.(ed25519.PublicKey)
	if ok && opts.HashFunc() == 0 {
		return s.SignMessage(rand, digest, opts)
	}

	return nil, errors.New("SSH agent keys can't sign a digest")
}

// SignMessage has the agent hash and sign the message.
func (s *sshAgentSigner) SignMessage(_ io.Reader, msg []byte, opts crypto.SignerOpts) ([]byte, error) {
	// The agent picks the hash from the key type.
	ecdsaKey, isECDSA := s.pub.(*ecdsa.PublicKey)
	if isECDSA {
		hashes := map[int]crypto.Hash{256: crypto.SHA256, 384: crypto.SHA384, 521: crypto.SHA512}
		if opts.HashFunc() != hashes[ecdsaKey.Curve.Params().BitSize] {
			return nil, fmt.Errorf("Hash %v can't be used with this SSH agent key", opts.HashFunc())
		}
	}

	conn, client, err := sshAgentConnect()
	if err != nil {
		return nil, err
	}

	defer func() { _ = conn.Close() }()

	sig, err := client.Sign(s.key, msg)
	if err != nil {
		return nil, fmt.Errorf("Failed to sign with SSH agent key %s: %w", ssh.FingerprintSHA256(s.key), err)
	}

	if !isECDSA {
		return sig.Blob, nil
	}

	// Convert the SSH signature to ASN.1.
	var rs struct {
		R *big.Int
		S *big.Int
	}

	err = ssh.Unmarshal(sig.Blob, &rs)
	if err != nil {
		return nil, err
	}

	return asn1.Marshal(rs)
}

// sshAgentConnect connects to the SSH agent.
func sshAgentConnect() (net.Conn, agent.ExtendedAgent, error) {
	socket := os.Getenv("SSH_AUTH_SOCK")
	if socket == "" {
		return nil, nil, errors.New("No SSH agent available (SSH_AUTH_SOCK isn't set)")
	}

	conn, err := net.Dial("unix", socket)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to connect to the SSH agent: %w", err)
	}

	return conn, agent.NewClient(conn), nil
}

// newSSHAgentSigner returns a signer for a public key, checking that it can be used for TLS.
func newSSHAgentSigner(pub crypto.PublicKey) (*sshAgentSigner, error) {
	switch pub.(type) {
	case ed25519.PublicKey, *ecdsa.PublicKey:
	default:
		return nil, errors.New("Only Ed25519 and ECDSA SSH agent keys are supported")
	}

	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}

	return &sshAgentSigner{key: key, pub: pub}, nil
}

// sshAgentKey looks for a usable key in the SSH agent.
// When more than one is present, match selects it by fingerprint or comment.
func sshAgentKey(match string) (*sshAgentSigner, error) {
	conn, client, err := sshAgentConnect()
	if err != nil {
		return nil, err
	}

	defer func() { _ = conn.Close() }()

	keys, err := client.List()
	if err != nil {
		return nil, fmt.Errorf("Failed to list SSH agent keys: %w", err)
	}

	var signers []*sshAgentSigner
	var skipped []string

	for _, key := range keys {
		fingerprint := ssh.FingerprintSHA256(key)
		if match != "" && match != fingerprint && match != strings.TrimPrefix(fingerprint, "SHA256:") && match != key.Comment {
			continue
		}

		parsed, err := ssh.ParsePublicKey(key.Blob)
		if err != nil {
			continue
		}

		// Security keys sign a wrapped message and RSA keys can't do PSS, neither works for TLS.
		cryptoKey, ok := parsed.(ssh.CryptoPublicKey)
		if !ok || strings.HasPrefix(key.Format, "sk-") {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", fingerprint, key.Format))
			continue
		}

		signer, err := newSSHAgentSigner(cryptoKey.CryptoPublicKey())
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", fingerprint, key.Format))
			continue
		}

		signers = append(signers, signer)
	}

	if len(signers) == 0 {
		if len(skipped) > 0 {
			return nil, fmt.Errorf("No usable key in the SSH agent, only Ed25519 and ECDSA keys are supported (skipped %s)", strings.Join(skipped, ", "))
		}

		if match == "" {
			return nil, errors.New("No key in the SSH agent")
		}

		return nil, fmt.Errorf("No key matching %q in the SSH agent", match)
	}

	if len(signers) > 1 {
		fingerprints := make([]string, 0, len(signers))
		for _, signer := range signers {
			fingerprints = append(fingerprints, ssh.FingerprintSHA256(signer.key))
		}

		return nil, fmt.Errorf("More than one usable key in the SSH agent, select one of %s", strings.Join(fingerprints, ", "))
	}

	return signers[0], nil
}

// HasSSHAgentCertificate will return true if a certificate was generated for an SSH agent key.
func (c *Config) HasSSHAgentCertificate() bool {
	return c.HasFile(agentCertFile)
}

// GenerateSSHAgentCertificate creates the certificate for a key held by the SSH agent.
// When the agent holds more than one usable key, match selects it by fingerprint or comment.
func (c *Config) GenerateSSHAgentCertificate(match string) error {
	signer, err := sshAgentKey(match)
	if err != nil {
		return err
	}

	cert, err := localtls.GenerateSignerCert(signer)
	if err != nil {
		return err
	}

	return c.WriteFile(agentCertFile, cert, 0o644)
}

// GetSSHAgentCertificate returns the client certificate, signer and CA to use with the SSH agent (with optional remote name).
func (c *Config) GetSSHAgentCertificate(name string) (string, crypto.Signer, string, error) {
	// A remote-specific certificate takes precedence.
	fileCert := agentCertFile
	fileCA := "client.ca"

	if name != "" && c.HasFile(ClientCertFile(name, "crt")) {
		fileCert = ClientCertFile(name, "crt")
		fileCA = ClientCertFile(name, "ca")
	}

	if !c.HasFile(fileCert) {
		return "", nil, "", errors.New("Missing SSH agent client certificate")
	}

	content, err := c.ReadFile(fileCert)
	if err != nil {
		return "", nil, "", err
	}

	block, _ := pem.Decode(content)
	if block == nil {
		return "", nil, "", fmt.Errorf("Invalid certificate in %s", c.ConfigPath(fileCert))
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", nil, "", err
	}

	signer, err := newSSHAgentSigner(cert.PublicKey)
	if err != nil {
		return "", nil, "", err
	}

	var ca string
	if c.HasFile(fileCA) {
		caContent, err := c.ReadFile(fileCA)
		if err != nil {
			return "", nil, "", err
		}

		ca = string(caContent)
	}

	return string(content), signer, ca, nil
}
