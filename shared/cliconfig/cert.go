package cliconfig

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/kballard/go-shellquote"
	"golang.org/x/crypto/ssh"

	localtls "github.com/lxc/incus/v7/shared/tls"
)

// HasClientCertificate will return true if a client certificate has already been generated.
func (c *Config) HasClientCertificate() bool {
	return c.HasFile("client.crt") && c.HasFile("client.key")
}

// HasRemoteClientCertificate will return true if a remote-specific client certificate is present.
func (c *Config) HasRemoteClientCertificate(name string) bool {
	return c.HasFile(ClientCertFile(name, "crt")) && c.HasFile(ClientCertFile(name, "key"))
}

// GetClientCertificate returns the client certificate, key and CA (with optional remote name).
func (c *Config) GetClientCertificate(name string) (string, string, string, error) {
	// Use the provided value if present.
	if c.Remotes[name].TLS != nil {
		return c.Remotes[name].TLS.Certificate, c.Remotes[name].TLS.Key, c.Remotes[name].TLS.CA, nil
	}

	// Values.
	var tlsClientCert string
	var tlsClientKey string
	var tlsClientCA string

	// Certificate files.
	fileClientCertificate := "client.crt"
	fileClientKey := "client.key"
	fileClientCA := "client.ca"

	if c.HasRemoteClientCertificate(name) {
		fileClientCertificate = ClientCertFile(name, "crt")
		fileClientKey = ClientCertFile(name, "key")
		fileClientCA = ClientCertFile(name, "ca")
	}

	if c.HasFile(fileClientCertificate) {
		content, err := c.ReadFile(fileClientCertificate)
		if err != nil {
			return "", "", "", err
		}

		tlsClientCert = string(content)
	}

	// Client CA
	if c.HasFile(fileClientCA) {
		content, err := c.ReadFile(fileClientCA)
		if err != nil {
			return "", "", "", err
		}

		tlsClientCA = string(content)
	}

	// Client key
	if c.HasFile(fileClientKey) {
		content, err := c.ReadFile(fileClientKey)
		if err != nil {
			return "", "", "", err
		}

		content, err = c.DecryptRemoteClientKey(content, c.ConfigPath(fileClientKey), name)
		if err != nil {
			return "", "", "", err
		}

		tlsClientKey = string(content)
	}

	// Cache for future use.
	remote := c.Remotes[name]

	remote.TLS = &RemoteTLS{
		Certificate: tlsClientCert,
		Key:         tlsClientKey,
		CA:          tlsClientCA,
	}

	c.Remotes[name] = remote

	return tlsClientCert, tlsClientKey, tlsClientCA, nil
}

// DecryptClientKey decrypts a client key in memory, prompting for its password when needed.
func (c *Config) DecryptClientKey(content []byte, path string) ([]byte, error) {
	return c.DecryptRemoteClientKey(content, path, "")
}

// keyPassword gets the password of a client key from the helper or the prompt.
func (c *Config) keyPassword(path string, remote string) (string, error) {
	if c.Defaults.KeyHelper == "" {
		if c.PromptPassword == nil {
			return "", errors.New("Private key is password protected and no helper was configured")
		}

		return c.PromptPassword(path)
	}

	cmdSlice, err := shellquote.Split(c.Defaults.KeyHelper)
	if err != nil {
		return "", err
	}

	if len(cmdSlice) == 0 {
		return "", errors.New("Invalid key helper")
	}

	cmd := exec.Command(cmdSlice[0], cmdSlice[1:]...)
	cmd.Env = append(os.Environ(), "INCUS_KEY_PATH="+path, "INCUS_KEY_REMOTE="+remote)
	cmd.Stderr = os.Stderr

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("Failed to get the password for %s: %w", path, err)
	}

	return strings.TrimRight(string(out), "\r\n"), nil
}

// DecryptRemoteClientKey decrypts the client key of a remote in memory, getting its password when needed.
func (c *Config) DecryptRemoteClientKey(content []byte, path string, remote string) ([]byte, error) {
	pemKey, _ := pem.Decode(content)
	if pemKey == nil {
		return content, nil
	}

	// Golang has deprecated all methods relating to PEM encryption due to a vulnerability.
	// However, the weakness does not make PEM unsafe for our purposes as it pertains to password protection on the
	// key file (client.key is only readable to the user in any case), so we'll ignore deprecation.
	isEncrypted := x509.IsEncryptedPEMBlock(pemKey) //nolint:staticcheck
	isSSH := pemKey.Type == "OPENSSH PRIVATE KEY"
	if isEncrypted || isSSH {
		password, err := c.keyPassword(path, remote)
		if err != nil {
			return nil, err
		}

		if isSSH {
			sshKey, err := ssh.ParseRawPrivateKeyWithPassphrase(content, []byte(password))
			if err != nil {
				return nil, err
			}

			ecdsaKey, okEcdsa := sshKey.(*ecdsa.PrivateKey)
			rsaKey, okRsa := sshKey.(*rsa.PrivateKey)
			if okEcdsa {
				derKey, err := x509.MarshalECPrivateKey(ecdsaKey)
				if err != nil {
					return nil, err
				}

				content = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: derKey})
			} else if okRsa {
				derKey := x509.MarshalPKCS1PrivateKey(rsaKey)
				content = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: derKey})
			} else {
				return nil, fmt.Errorf("Unsupported key type: %T", sshKey)
			}
		} else {
			derKey, err := x509.DecryptPEMBlock(pemKey, []byte(password)) //nolint:staticcheck
			if err != nil {
				return nil, err
			}

			content = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: derKey})
		}
	}

	return content, nil
}

// GenerateClientCertificate will generate the needed client.crt and client.key if needed.
func (c *Config) GenerateClientCertificate() error {
	if c.HasClientCertificate() {
		return nil
	}

	certf := c.ConfigPath("client.crt")
	keyf := c.ConfigPath("client.key")

	return localtls.FindOrGenCert(certf, keyf, true, false)
}

// CopyGlobalCert will copy global (system-wide) certificates to the user config path.
func (c *Config) CopyGlobalCert(src string, dst string) error {
	copyFile := func(name string, newName string, mode os.FileMode) error {
		if !c.hasFile(true, name) {
			return nil
		}

		content, srcMode, err := c.readFile(true, name)
		if err != nil {
			return err
		}

		// Get the mode from the source file if not specified.
		if mode == 0 {
			mode = srcMode
		}

		return c.WriteFile(newName, content, mode)
	}

	// Server certificate.
	err := copyFile(ServerCertFile(src), ServerCertFile(dst), 0)
	if err != nil {
		return err
	}

	// Client certificate.
	err = copyFile(ClientCertFile(src, "crt"), ClientCertFile(dst, "crt"), 0)
	if err != nil {
		return err
	}

	// Client key.
	err = copyFile(ClientCertFile(src, "key"), ClientCertFile(dst, "key"), 0o600)
	if err != nil {
		return err
	}

	// Client CA.
	err = copyFile(ClientCertFile(src, "ca"), ClientCertFile(dst, "ca"), 0)
	if err != nil {
		return err
	}

	return nil
}
