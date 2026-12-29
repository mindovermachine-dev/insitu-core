package insitu

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type lockedFile struct {
	Digest     string `yaml:"digest" json:"digest"`
	Executable bool   `yaml:"executable,omitempty" json:"executable,omitempty"`
}

var errCacheMismatch = errors.New("cache does not match the lock")

func validateRemoteFolder(folder RemoteFolder) error {
	if remoteInventoryName(folder) == "" {
		return fmt.Errorf("remote folder is missing %s or inventory.yml", inventoryFile)
	}
	for name := range folder {
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00") || !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("unsafe remote file path %q", name)
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if _, exists := folder[parent]; exists {
				return fmt.Errorf("remote file path %q conflicts with %q", name, parent)
			}
		}
	}
	return nil
}

func remoteInventoryName[V any](folder map[string]V) string {
	if _, ok := folder[inventoryFile]; ok {
		return inventoryFile
	}
	if _, ok := folder["inventory.yml"]; ok {
		return "inventory.yml"
	}
	return ""
}

func parseRemoteFolder(folder RemoteFolder, reference string) ([]Task, error) {
	if err := validateRemoteFolder(folder); err != nil {
		return nil, fmt.Errorf("remote import %q: %w", reference, err)
	}
	return parseImportedContent(folder[remoteInventoryName(folder)].Content, reference)
}

func lockedFiles(folder RemoteFolder) map[string]lockedFile {
	files := make(map[string]lockedFile, len(folder))
	for name, file := range folder {
		digest := sha256.Sum256(file.Content)
		files[name] = lockedFile{Digest: hex.EncodeToString(digest[:]), Executable: file.Executable}
	}
	return files
}

func validateLockedFiles(files map[string]lockedFile) error {
	names := make(RemoteFolder, len(files))
	for name := range files {
		names[name] = RemoteFile{}
	}
	if err := validateRemoteFolder(names); err != nil {
		return fmt.Errorf("invalid file list (run fetch): %w", err)
	}
	return nil
}

// cacheParts returns the readable folder of a location below the cache root:
// provider, lower-cased repository path, and inventory name.
func cacheParts(location RemoteLocation) ([]string, error) {
	repository, name, _ := strings.Cut(location.InventoryIdentity, ":")
	parts := strings.Split(strings.ToLower(location.ProviderIdentity+"/"+repository), "/")
	if name != "" {
		parts = append(parts, strings.Split(name, "/")...)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\:\x00") {
			return nil, fmt.Errorf("identity %q cannot be used as a cache path", location.InventoryIdentity)
		}
	}
	return parts, nil
}

func cachePath(dir string, location RemoteLocation) (string, error) {
	if err := validateLocation(location); err != nil {
		return "", err
	}
	parts, err := cacheParts(location)
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{dir, cacheDir}, parts...)...), nil
}

// validateCacheLayout rejects imports that would share or nest cache folders.
func validateCacheLayout(lock Lock) error {
	locations := make(map[string]RemoteLocation, len(lock.Imports))
	for _, entry := range lock.Imports {
		parts, err := cacheParts(entry.Location)
		if err != nil {
			return err
		}
		key := strings.Join(parts, "/")
		for other, location := range locations {
			same := key == other && location == entry.Location
			if !same && (key == other || strings.HasPrefix(key, other+"/") || strings.HasPrefix(other, key+"/")) {
				return fmt.Errorf("imports of %q and %q need the same cache folder; a project can use one revision of an inventory", location.InventoryIdentity, entry.Location.InventoryIdentity)
			}
		}
		locations[key] = entry.Location
	}
	return nil
}

func checkCacheDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cache path %q must be a real directory", dir)
	}
	return nil
}

// checkCacheDirectories checks root and each directory below it, so that no
// symlink can redirect the cache.
func checkCacheDirectories(root string, parts []string) error {
	current := root
	if err := checkCacheDirectory(current); err != nil {
		return err
	}
	for _, part := range parts {
		current = filepath.Join(current, part)
		if err := checkCacheDirectory(current); err != nil {
			return err
		}
	}
	return nil
}

func makeCacheDirectories(root string, parts []string) error {
	current := root
	for _, part := range parts {
		current = filepath.Join(current, part)
		if err := os.Mkdir(current, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := checkCacheDirectory(current); err != nil {
			return err
		}
	}
	return nil
}

func readRegularFile(name string) ([]byte, os.FileMode, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("cache file %q must be a regular file", name)
	}
	data, err := os.ReadFile(name)
	return data, info.Mode(), err
}

// readCache verifies a cached folder against the lock. It returns the
// inventory document and the folder that holds it.
func readCache(dir string, entry LockEntry) ([]byte, string, error) {
	folder, err := cachePath(dir, entry.Location)
	if err != nil {
		return nil, "", err
	}
	parts, err := cacheParts(entry.Location)
	if err != nil {
		return nil, "", err
	}
	if err := checkCacheDirectories(filepath.Join(dir, cacheDir), parts); err != nil {
		return nil, "", err
	}
	inventoryName := remoteInventoryName(entry.Files)
	var inventory []byte
	for name, expected := range entry.Files {
		fileParts := strings.Split(name, "/")
		if err := checkCacheDirectories(folder, fileParts[:len(fileParts)-1]); err != nil {
			return nil, "", err
		}
		content, mode, err := readRegularFile(filepath.Join(folder, filepath.FromSlash(name)))
		if err != nil {
			return nil, "", err
		}
		digest := sha256.Sum256(content)
		if hex.EncodeToString(digest[:]) != expected.Digest || (mode&0o111 != 0) != expected.Executable {
			return nil, "", fmt.Errorf("%w: file %q differs", errCacheMismatch, name)
		}
		if name == inventoryName {
			inventory = content
		}
	}
	return inventory, folder, nil
}

func writeCacheFiles(dir string, folder RemoteFolder) error {
	for name, file := range folder {
		parts := strings.Split(name, "/")
		if err := makeCacheDirectories(dir, parts[:len(parts)-1]); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if file.Executable {
			mode = 0o755
		}
		if err := atomicWrite(filepath.Join(dir, filepath.FromSlash(name)), file.Content, mode); err != nil {
			return err
		}
	}
	return nil
}

// writeCache replaces the cached folder of a location with the given files.
func writeCache(dir string, location RemoteLocation, folder RemoteFolder) (string, error) {
	entry, err := cachePath(dir, location)
	if err != nil {
		return "", err
	}
	parts, err := cacheParts(location)
	if err != nil {
		return "", err
	}
	if _, err := parseRemoteFolder(folder, location.InventoryIdentity); err != nil {
		return "", err
	}
	root := filepath.Join(dir, cacheDir)
	if _, err := ensureCacheDir(root); err != nil {
		return "", err
	}
	if err := makeCacheDirectories(root, parts[:len(parts)-1]); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(root, ".insitu-staging-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0o755); err != nil {
		return "", err
	}
	if err := writeCacheFiles(staging, folder); err != nil {
		return "", err
	}
	backup := staging + "-previous"
	replaced := false
	if err := checkCacheDirectory(entry); err == nil {
		if err := os.Rename(entry, backup); err != nil {
			return "", err
		}
		replaced = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(staging, entry); err != nil {
		if replaced {
			err = errors.Join(err, os.Rename(backup, entry))
		}
		return "", err
	}
	if err := os.RemoveAll(backup); err != nil {
		return "", fmt.Errorf("remove cache backup %q: %w", backup, err)
	}
	return entry, nil
}
