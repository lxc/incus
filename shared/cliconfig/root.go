package cliconfig

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/lxc/incus/v7/shared/logger"
)

// ServerCertFile returns the remote's server certificate, relative to the configuration directory.
func ServerCertFile(remote string) string {
	return filepath.Join("servercerts", fmt.Sprintf("%s.crt", remote))
}

// ClientCertFile returns one of the remote's client certificate files (crt, key or ca), relative to the configuration directory.
func ClientCertFile(remote string, ext string) string {
	return filepath.Join("clientcerts", fmt.Sprintf("%s.%s", remote, ext))
}

// OIDCTokenFile returns the remote's OIDC tokens, relative to the configuration directory.
func OIDCTokenFile(remote string) string {
	return filepath.Join("oidctokens", fmt.Sprintf("%s.json", remote))
}

// CookiesFile returns the remote's cookie jar, relative to the configuration directory.
func CookiesFile(remote string) string {
	return filepath.Join("jars", remote)
}

// openRoot opens the user or global configuration directory.
func (c *Config) openRoot(global bool) (*os.Root, error) {
	if global {
		return os.OpenRoot(c.GlobalConfigPath())
	}

	return os.OpenRoot(c.ConfigDir)
}

// hasFile checks for a file within the user or global configuration directory.
func (c *Config) hasFile(global bool, name string) bool {
	root, err := c.openRoot(global)
	if err != nil {
		return false
	}

	defer logger.WarnOnError(root.Close, "Failed to close configuration directory")

	_, err = root.Stat(name)

	return err == nil
}

// readFile reads a file within the user or global configuration directory.
func (c *Config) readFile(global bool, name string) ([]byte, os.FileMode, error) {
	root, err := c.openRoot(global)
	if err != nil {
		return nil, 0, err
	}

	defer logger.WarnOnError(root.Close, "Failed to close configuration directory")

	fInfo, err := root.Stat(name)
	if err != nil {
		return nil, 0, err
	}

	content, err := root.ReadFile(name)
	if err != nil {
		return nil, 0, err
	}

	return content, fInfo.Mode().Perm(), nil
}

// HasFile checks for a file within the configuration directory.
func (c *Config) HasFile(name string) bool {
	return c.hasFile(false, name)
}

// ReadFile reads a file within the configuration directory.
func (c *Config) ReadFile(name string) ([]byte, error) {
	content, _, err := c.readFile(false, name)

	return content, err
}

// WriteFile writes a file within the configuration directory, creating missing directories.
func (c *Config) WriteFile(name string, data []byte, perm os.FileMode) error {
	err := os.MkdirAll(c.ConfigDir, 0o750)
	if err != nil {
		return err
	}

	root, err := c.openRoot(false)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(root.Close, "Failed to close configuration directory")

	err = root.MkdirAll(filepath.Dir(name), 0o750)
	if err != nil {
		return err
	}

	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}

	defer logger.WarnOnErrorExcept(f.Close, []error{os.ErrClosed}, "Failed to close file")

	// Existing files get the requested mode too.
	err = f.Chmod(perm)
	if err != nil {
		return err
	}

	_, err = f.Write(data)
	if err != nil {
		return err
	}

	return f.Close()
}

// RemoveFile removes a file within the configuration directory.
func (c *Config) RemoveFile(name string) error {
	root, err := c.openRoot(false)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(root.Close, "Failed to close configuration directory")

	return root.Remove(name)
}

// RenameFile renames a file within the configuration directory.
func (c *Config) RenameFile(oldName string, newName string) error {
	root, err := c.openRoot(false)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(root.Close, "Failed to close configuration directory")

	return root.Rename(oldName, newName)
}
