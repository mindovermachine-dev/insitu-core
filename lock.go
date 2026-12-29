package insitu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const lockVersion = 3

// Lock records each requested remote reference and the immutable location
// selected when the lock was refreshed.
type Lock struct {
	Version int         `yaml:"version" json:"version"`
	Imports []LockEntry `yaml:"imports" json:"imports"`
}

// LockEntry is one ordered remote import in insitu.inventory.lock.
type LockEntry struct {
	Requested string                `yaml:"requested" json:"requested"`
	Location  RemoteLocation        `yaml:"location" json:"location"`
	TaskIDs   []string              `yaml:"tasks" json:"tasks"`
	Files     map[string]lockedFile `yaml:"files" json:"files"`
}

// RefreshLock resolves every remote reference, validates and caches its
// inventory, and atomically writes insitu.inventory.lock after all imports pass.
func RefreshLock(ctx context.Context, options Options) error {
	projectDir, err := projectDirectory(options)
	if err != nil {
		return err
	}
	config, err := readConfig(projectDir)
	if err != nil {
		return err
	}
	items, err := readInventory(filepath.Join(projectDir, inventoryFile))
	if err != nil {
		return err
	}
	lock := Lock{Version: lockVersion, Imports: []LockEntry{}}
	tasks := make(map[string]Task)
	var folders []RemoteFolder
	for _, item := range items {
		if item.task != nil || !strings.HasPrefix(item.reference, "@@") {
			continue
		}
		if options.Provider == nil {
			return fmt.Errorf("remote import %q requires a remote provider", item.reference)
		}
		location, err := options.Provider.ResolveRemote(ctx, item.reference)
		if err != nil {
			return fmt.Errorf("resolve remote import %q: %w", item.reference, err)
		}
		if err := validateLocation(location); err != nil {
			return fmt.Errorf("resolve remote import %q: %w", item.reference, err)
		}
		folder, err := options.Provider.FetchRemote(ctx, location)
		if err != nil {
			return fmt.Errorf("fetch remote import %q at %s: %w", item.reference, location.Revision, err)
		}
		remoteTasks, err := parseRemoteFolder(folder, item.reference)
		if err != nil {
			return err
		}
		for _, task := range remoteTasks {
			task.Source = item.reference
			replaceTask(tasks, task)
		}
		lock.Imports = append(lock.Imports, LockEntry{Requested: item.reference, Location: location, TaskIDs: taskIDs(remoteTasks), Files: lockedFiles(folder)})
		folders = append(folders, folder)
	}
	for _, item := range items {
		if item.task != nil || strings.HasPrefix(item.reference, "@@") {
			continue
		}
		localTasks, err := loadLocalImport(item.reference, filepath.Join(projectDir, inventoryFile))
		if err != nil {
			return err
		}
		for _, task := range localTasks {
			task.Source = item.reference
			replaceTask(tasks, task)
		}
	}
	if err := appendProjectTasks(tasks, items); err != nil {
		return err
	}
	if err := validateProject(config, tasks); err != nil {
		return err
	}
	if err := validateLock(lock); err != nil {
		return err
	}
	for i, entry := range lock.Imports {
		if _, err := writeCache(projectDir, entry.Location, folders[i]); err != nil {
			return fmt.Errorf("cache remote import %q: %w", entry.Requested, err)
		}
	}
	if err := writeLock(projectDir, lock); err != nil {
		return fmt.Errorf("write %s: %w", lockFile, err)
	}
	return nil
}

// Sync restores remote folders from the lock without reading project
// configuration, resolving references, or modifying the lock.
func Sync(ctx context.Context, options Options) error {
	dir, err := projectDirectory(options)
	if err != nil {
		return err
	}
	lock, err := readLock(dir)
	if err != nil {
		return err
	}
	for _, entry := range lock.Imports {
		if options.Provider == nil {
			return fmt.Errorf("remote import %q requires a remote provider", entry.Requested)
		}
		folder, err := options.Provider.FetchRemote(ctx, entry.Location)
		if err != nil {
			return fmt.Errorf("fetch locked import %q: %w", entry.Requested, err)
		}
		tasks, err := parseRemoteFolder(folder, entry.Requested)
		if err != nil {
			return err
		}
		if !slices.Equal(taskIDs(tasks), entry.TaskIDs) {
			return fmt.Errorf("locked task index for %q does not match inventory; run fetch", entry.Requested)
		}
		if !maps.Equal(lockedFiles(folder), entry.Files) {
			return fmt.Errorf("content of %q does not match the lock; run fetch", entry.Requested)
		}
		if _, err := writeCache(dir, entry.Location, folder); err != nil {
			return fmt.Errorf("restore locked import %q: %w", entry.Requested, err)
		}
	}
	return nil
}

// LoadProject loads local definitions and available locked inventories offline.
func LoadProject(_ context.Context, options Options) (*Project, error) {
	projectDir, err := projectDirectory(options)
	if err != nil {
		return nil, err
	}
	config, err := readConfig(projectDir)
	if err != nil {
		return nil, err
	}
	items, err := readInventory(filepath.Join(projectDir, inventoryFile))
	if err != nil {
		return nil, err
	}
	var remoteRefs []string
	for _, item := range items {
		if item.task == nil && strings.HasPrefix(item.reference, "@@") {
			remoteRefs = append(remoteRefs, item.reference)
		}
	}
	lock, err := readLock(projectDir)
	missingLock := errors.Is(err, os.ErrNotExist)
	if err != nil && !missingLock {
		return nil, err
	}
	tasks := make(map[string]Task)
	unavailable := make(map[string]string)
	var incomplete, lockedRefs []string
	if missingLock && len(remoteRefs) > 0 {
		incomplete = append(incomplete, "remote inventories have no lock; run fetch")
	}
	for _, entry := range lock.Imports {
		lockedRefs = append(lockedRefs, entry.Requested)
		content, folder, err := readCache(projectDir, entry)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, errCacheMismatch) {
			state := "is missing"
			if errors.Is(err, errCacheMismatch) {
				state = "does not match the lock"
			}
			incomplete = append(incomplete, fmt.Sprintf("cache for %q %s; run fetch --sync", entry.Requested, state))
			for _, id := range entry.TaskIDs {
				tasks[id] = Task{ID: id, Source: entry.Requested}
				unavailable[id] = entry.Requested
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read cached import %q: %w", entry.Requested, err)
		}
		remoteTasks, err := parseImportedContent(content, entry.Requested)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(taskIDs(remoteTasks), entry.TaskIDs) {
			return nil, fmt.Errorf("locked task index for %q does not match cached inventory; run fetch", entry.Requested)
		}
		for _, task := range remoteTasks {
			task.Command = expandFolderMarker(task.Command, folder)
			task.Source = entry.Requested
			replaceTask(tasks, task)
			delete(unavailable, task.ID)
		}
	}
	for _, item := range items {
		if item.task != nil || strings.HasPrefix(item.reference, "@@") {
			continue
		}
		localTasks, err := loadLocalImport(item.reference, filepath.Join(projectDir, inventoryFile))
		if err != nil {
			return nil, err
		}
		for _, task := range localTasks {
			task.Source = item.reference
			replaceTask(tasks, task)
			delete(unavailable, task.ID)
		}
	}
	for _, item := range items {
		if item.task != nil {
			task := *item.task
			task.Command = expandFolderMarker(task.Command, projectDir)
			task.Source = inventoryFile
			replaceTask(tasks, task)
			delete(unavailable, task.ID)
		}
	}
	if missingLock && len(remoteRefs) > 0 {
		waves := make(map[string]bool)
		for _, wave := range config.Waves {
			waves[wave.ID] = true
		}
		for _, wave := range config.Waves {
			for _, entry := range wave.Entries {
				if _, exists := tasks[entry.ID]; !exists && !waves[entry.ID] {
					tasks[entry.ID] = Task{ID: entry.ID}
					unavailable[entry.ID] = "unlocked remote inventory"
				}
			}
		}
	}
	if err := validateProject(config, tasks); err != nil {
		return nil, err
	}
	project := &Project{
		Dir: projectDir, Config: config, Tasks: tasks, Defaults: config.Defaults,
		Waves: make(map[string]Wave, len(config.Waves)), Incomplete: incomplete,
		ManifestImports: remoteRefs, LockedImports: lockedRefs, Unavailable: unavailable,
		unknownRemote: missingLock && len(remoteRefs) > 0,
	}
	for _, wave := range config.Waves {
		project.Waves[wave.ID] = wave
	}
	return project, nil
}

func taskIDs(tasks []Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

func appendProjectTasks(tasks map[string]Task, items []inventoryItem) error {
	for _, item := range items {
		if item.task != nil {
			replaceTask(tasks, *item.task)
		}
	}
	return nil
}

func replaceTask(tasks map[string]Task, task Task) { tasks[task.ID] = task }

func projectDirectory(options Options) (string, error) {
	if strings.TrimSpace(options.ProjectDir) == "" {
		return "", errors.New("project directory must be specified")
	}
	dir, err := filepath.Abs(options.ProjectDir)
	if err != nil {
		return "", fmt.Errorf("resolve project directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("project directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("project path %q is not a directory", dir)
	}
	return dir, nil
}

func parseImportedContent(content []byte, reference string) ([]Task, error) {
	if err := requireInventorySequence(content, "remote import "+reference); err != nil {
		return nil, err
	}
	var doc inventoryDocument
	decoder := yaml.NewDecoder(strings.NewReader(string(content)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("remote import %q has invalid content: %w", reference, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("remote import %q has multiple YAML documents", reference)
		}
		return nil, fmt.Errorf("remote import %q has invalid content: %w", reference, err)
	}
	tasks := make([]Task, 0, len(doc.Inventory))
	for i := range doc.Inventory {
		node := &doc.Inventory[i]
		if node.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("remote import %q inventory item %d must be a task mapping", reference, i+1)
		}
		task, err := decodeTaskNode(node)
		if err != nil {
			return nil, fmt.Errorf("remote import %q inventory item %d: %w", reference, i+1, err)
		}
		if err := validateTask(task); err != nil {
			return nil, fmt.Errorf("remote import %q inventory item %d: %w", reference, i+1, err)
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func validateLocation(location RemoteLocation) error {
	if strings.TrimSpace(location.ProviderIdentity) == "" ||
		strings.TrimSpace(location.InventoryIdentity) == "" ||
		strings.TrimSpace(location.Revision) == "" {
		return errors.New("provider, inventory, and immutable revision identities must be nonempty")
	}
	if filepath.IsAbs(location.Folder) || strings.Contains(location.Folder, `\`) {
		return fmt.Errorf("unsafe remote folder %q", location.Folder)
	}
	for _, part := range strings.Split(location.Folder, "/") {
		if part == ".." || part == "." {
			return fmt.Errorf("unsafe remote folder %q", location.Folder)
		}
	}
	return nil
}

func validateLock(lock Lock) error {
	if lock.Version != lockVersion {
		return fmt.Errorf("%s has unsupported version %d; run fetch", lockFile, lock.Version)
	}
	for _, entry := range lock.Imports {
		if entry.Requested == "" || entry.TaskIDs == nil {
			return fmt.Errorf("%s has an invalid remote import or task index; run fetch", lockFile)
		}
		for _, id := range entry.TaskIDs {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("%s has an empty task ID; run fetch", lockFile)
			}
		}
		if err := validateLocation(entry.Location); err != nil {
			return fmt.Errorf("%s import %q: %w", lockFile, entry.Requested, err)
		}
		if err := validateLockedFiles(entry.Files); err != nil {
			return fmt.Errorf("%s import %q: %w", lockFile, entry.Requested, err)
		}
	}
	return validateCacheLayout(lock)
}

func readLock(dir string) (Lock, error) {
	var lock Lock
	if err := decodeStrictFile(filepath.Join(dir, lockFile), &lock); err != nil {
		return Lock{}, fmt.Errorf("remote imports require a valid %s: %w", lockFile, err)
	}
	if err := validateLock(lock); err != nil {
		return Lock{}, err
	}
	return lock, nil
}

func writeLock(dir string, lock Lock) error {
	data, err := yaml.Marshal(lock)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, lockFile), data, 0o644)
}

func ensureCacheDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("cache path %q must be a real directory", path)
		}
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ensureCacheDir(path)
		}
		return false, err
	}
	if err := os.WriteFile(filepath.Join(path, ".gitignore"), []byte("*\n"), 0o644); err != nil {
		_ = os.Remove(filepath.Join(path, ".gitignore"))
		_ = os.Remove(path)
		return true, err
	}
	return true, nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".insitu-tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}
