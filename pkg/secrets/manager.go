// Package secrets handles secure injection of sensitive data into containers.
// Secrets are read from the filesystem (default: /etc/quartermaster/secrets/)
// and exposed to containers as read-only files mounted at /run/secrets/.
package secrets

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SecretData holds the resolved content for a single secret reference.
type SecretData struct {
	Name    string // The name used in the container (e.g., "DB_PASSWORD")
	Content []byte // The raw secret content
	Path    string // The original filesystem path
}

// Manager handles loading secrets from the host filesystem.
// Supports both plaintext and encrypted (NaCl secretbox) modes.
type Manager struct {
	secretsDir string
	masterKey  []byte // if set, secrets are decrypted with this key
}

// NewManager creates a new Secret Manager that reads from the given directory.
func NewManager(secretsDir string) *Manager {
	return &Manager{secretsDir: secretsDir}
}

// WithEncryption sets the master key for decrypting secrets at rest.
// When set, secret files are expected to be encrypted (base64-encoded NaCl secretbox).
// When nil (default), secrets are read as plaintext.
func (m *Manager) WithEncryption(masterKey []byte) *Manager {
	m.masterKey = masterKey
	return m
}

// Resolve reads a single secret reference from disk and returns its content.
// secretRef is the filename within the secrets directory.
func (m *Manager) Resolve(name, secretRef string) (*SecretData, error) {
	// Prevent path traversal
	cleanRef := filepath.Clean(secretRef)
	if strings.Contains(cleanRef, "..") {
		return nil, fmt.Errorf("secret ref %q contains path traversal", secretRef)
	}

	path, err := resolveWithinDir(m.secretsDir, cleanRef)
	if err != nil {
		return nil, fmt.Errorf("secret %q: %w", name, err)
	}

	var data []byte

	// If encryption is enabled, try to decrypt; fall back to plaintext
	if len(m.masterKey) == KeySize {
		decrypted, decErr := DecryptFile(path, m.masterKey)
		if decErr == nil {
			data = decrypted
		} else {
			// Fall back to plaintext for backwards compatibility
			raw, rawErr := os.ReadFile(path)
			if rawErr != nil {
				if os.IsNotExist(rawErr) {
					return nil, fmt.Errorf("secret %q: file %q not found in %s", name, secretRef, m.secretsDir)
				}
				return nil, fmt.Errorf("secret %q: failed to read %s: %w", name, path, rawErr)
			}
			data = raw
		}
	} else {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("secret %q: file %q not found in %s", name, secretRef, m.secretsDir)
			}
			return nil, fmt.Errorf("secret %q: failed to read %s: %w", name, path, err)
		}
	}

	// Trim trailing newline (common in secret files)
	content := data
	if len(content) > 0 && content[len(content)-1] == '\n' {
		content = content[:len(content)-1]
	}

	return &SecretData{
		Name:    name,
		Content: content,
		Path:    path,
	}, nil
}

// resolveWithinDir joins ref onto dir and verifies the result stays inside dir
// after symlink resolution.  This stops a symlink planted in the secrets
// directory from causing an arbitrary host file to be read into a container.
//
// There is a small TOCTOU window between the check and the read; the secrets
// directory is expected to be 0700 and owned by the daemon user, which is the
// real control.  The containment check is defence in depth for a compromised
// or misconfigured directory.
func resolveWithinDir(dir, ref string) (string, error) {
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("secrets dir %q: %w", dir, err)
	}
	path := filepath.Join(base, ref)

	// EvalSymlinks fails when the file does not exist; leave that for the
	// caller's read to report.  When it resolves, enforce containment.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path, nil
	}
	rel, err := filepath.Rel(base, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("secret ref %q escapes secrets dir %q", ref, dir)
	}
	return path, nil
}

// ResolveAll resolves a list of secret references into a map of name -> content.
func (m *Manager) ResolveAll(refs []SecretRef) (map[string][]byte, error) {
	result := make(map[string][]byte, len(refs))
	for _, ref := range refs {
		secret, err := m.Resolve(ref.Name, ref.SecretRef)
		if err != nil {
			return nil, err
		}
		result[secret.Name] = secret.Content
	}
	return result, nil
}

// PrepareMountDir creates a temporary directory containing the resolved secrets
// as individual files. The caller is responsible for cleaning it up.
// Returns the path to the directory and a cleanup function.
func (m *Manager) PrepareMountDir(refs []SecretRef) (string, func(), error) {
	secrets, err := m.ResolveAll(refs)
	if err != nil {
		return "", nil, err
	}

	dir, err := os.MkdirTemp("", "quartermaster-secrets-")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create secrets tmp dir: %w", err)
	}

	cleanup := func() {
		os.RemoveAll(dir)
	}

	for name, content := range secrets {
		if !safeName(name) {
			cleanup()
			return "", nil, fmt.Errorf("unsafe secret name %q", name)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0400); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("failed to write secret %q: %w", name, err)
		}
	}

	return dir, cleanup, nil
}

// safeName reports whether name is a safe single path element for a secret
// file: a non-empty basename of letters, digits, '.', '_' and '-'. This blocks
// path traversal when secret names/keys are materialised into a mount dir.
func safeName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// SecretRef is a local type alias matching the design in pkg/types.
// We avoid importing pkg/types to keep this package dependency-free.
type SecretRef struct {
	Name      string
	SecretRef string
}

// CreateEncrypted encrypts a secret value and stores it in the secrets directory.
// The secret is encrypted with the manager's master key.
func (m *Manager) CreateEncrypted(name string, value []byte) error {
	if !safeName(name) {
		return fmt.Errorf("unsafe secret name %q", name)
	}
	if len(m.masterKey) != KeySize {
		return fmt.Errorf("cannot create encrypted secret: master key not configured")
	}

	path := filepath.Join(m.secretsDir, name)
	return EncryptFile(path, value, m.masterKey)
}

// ListNames returns the names of all secrets in the secrets directory.
func (m *Manager) ListNames() ([]string, error) {
	entries, err := os.ReadDir(m.secretsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	return names, nil
}
