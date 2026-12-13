package wasirun

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero"
	sys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
)

type Grants struct {
	Env   []string
	Read  []string
	Write []string
}

type Policy struct {
	Format     int          `json:"format"`
	Allow      Capabilities `json:"allow"`
	MaxThreads *int         `json:"max_threads,omitempty"`
}

type mount struct {
	name, dir string
	write     bool
}

type access struct {
	env        []string
	dirs       []mount
	roots      []*os.Root
	maxThreads int
}

func (a *access) close() {
	for _, root := range a.roots {
		_ = root.Close()
	}
}

func authorize(m *Manifest, g Grants, policyFile string) (access, error) {
	var a access
	var p Permissions
	if m != nil {
		p = m.Permissions
	}
	var policy Policy
	if policyFile != "" {
		if err := decode(policyFile, &policy); err != nil {
			return a, fmt.Errorf("WASI_PERMISSION_DENIED: policy: %w", err)
		}
		if policy.MaxThreads != nil {
			a.maxThreads = *policy.MaxThreads
			if a.maxThreads < 1 || a.maxThreads > MaxThreads {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: max_threads must be between 1 and %d", MaxThreads)
			}
		}
		if policy.Format != 1 || (Permissions{Required: policy.Allow}).Validate() != nil {
			return a, fmt.Errorf("WASI_PERMISSION_DENIED: invalid policy %s", policyFile)
		}
	}
	seen, granted := map[string]bool{}, map[string]bool{}
	for _, rule := range []struct {
		kind                             string
		required, optional, grant, allow []string
	}{
		{"env", p.Required.Env, p.Optional.Env, g.Env, policy.Allow.Env},
		{"read", p.Required.Read, p.Optional.Read, g.Read, policy.Allow.Read},
		{"write", p.Required.Write, p.Optional.Write, g.Write, policy.Allow.Write},
	} {
		for _, item := range rule.grant {
			slot, dir, assigned := strings.Cut(item, "=")
			if rule.kind == "env" && assigned || rule.kind != "env" && (!assigned || dir == "") {
				return a, fmt.Errorf("USAGE: invalid %s permission %q", rule.kind, item)
			}
			key := rule.kind + ":" + slot
			if seen[key] {
				return a, fmt.Errorf("USAGE: duplicate permission %s", key)
			}
			seen[key] = true
			if !slices.Contains(rule.required, slot) && !slices.Contains(rule.optional, slot) {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: application did not request %s", key)
			}
			if policyFile != "" && !slices.Contains(rule.allow, slot) {
				continue
			}
			if rule.kind == "env" {
				if _, exists := os.LookupEnv(slot); !exists {
					continue
				}
				a.env = append(a.env, slot)
			} else {
				a.dirs = append(a.dirs, mount{slot, dir, rule.kind == "write"})
			}
			granted[key] = true
		}
		for _, slot := range rule.required {
			if !granted[rule.kind+":"+slot] {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: required %s:%s was not granted", rule.kind, slot)
			}
		}
	}
	return a, nil
}

func (a *access) configure(config wazero.ModuleConfig) (wazero.ModuleConfig, error) {
	for _, key := range a.env {
		config = config.WithEnv(key, os.Getenv(key))
	}
	files := wazero.NewFSConfig()
	for _, entry := range a.dirs {
		root, err := os.OpenRoot(entry.dir)
		if err != nil {
			return nil, fmt.Errorf("WASI_PERMISSION_DENIED: %s: %w", entry.name, err)
		}
		a.roots = append(a.roots, root)
		fsys := &rootFS{AdaptFS: &sysfs.AdaptFS{FS: root.FS()}, root: root, writable: entry.write}
		files = files.(sysfs.FSConfig).WithSysFSMount(fsys, "/"+entry.name)
	}
	return config.WithFSConfig(files), nil
}

// Open through os.Root instead of concatenating forwarded paths. Only reading
// directories, regular file I/O and creating directories are supported. The
// adapter leaves link, rename, device and deletion operations unimplemented.
type rootFS struct {
	*sysfs.AdaptFS
	root     *os.Root
	writable bool
}

type opener func(string) (fs.File, error)

func (f opener) Open(name string) (fs.File, error) { return f(name) }

func localName(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, "\\:\x00") && filepath.IsLocal(filepath.FromSlash(name))
}

func (r *rootFS) OpenFile(name string, flag sys.Oflag, perm fs.FileMode) (sys.File, sys.Errno) {
	if !localName(name) {
		return nil, sys.EPERM
	}
	write := flag&(sys.O_TRUNC|sys.O_CREAT|sys.O_WRONLY|sys.O_RDWR|sys.O_APPEND) != 0
	if write && !r.writable {
		return nil, sys.EROFS
	}
	flags := os.O_RDONLY
	if flag&sys.O_RDWR != 0 {
		flags = os.O_RDWR
	} else if flag&sys.O_WRONLY != 0 {
		flags = os.O_WRONLY
	}
	if flag&sys.O_TRUNC != 0 {
		flags |= os.O_TRUNC
	}
	if flag&sys.O_CREAT != 0 {
		flags |= os.O_CREATE
	}
	if flag&sys.O_EXCL != 0 {
		flags |= os.O_EXCL
	}
	if flag&sys.O_APPEND != 0 {
		flags |= os.O_APPEND
	}
	fsAdapter := sysfs.AdaptFS{FS: opener(func(p string) (fs.File, error) {
		if !localName(p) {
			return nil, fs.ErrPermission
		}
		file := filepath.FromSlash(p)
		st, err := r.root.Stat(file)
		if err == nil && !st.Mode().IsRegular() && !st.IsDir() {
			return nil, fs.ErrPermission
		}
		if err == nil && flag&sys.O_DIRECTORY != 0 && !st.IsDir() {
			return nil, fs.ErrInvalid
		}
		return r.root.OpenFile(file, flags, 0600)
	})}
	return fsAdapter.OpenFile(name, flag, perm)
}

func (r *rootFS) Mkdir(name string, _ fs.FileMode) sys.Errno {
	if !r.writable {
		return sys.EROFS
	}
	if !localName(name) {
		return sys.EPERM
	}
	return sys.UnwrapOSError(r.root.Mkdir(filepath.FromSlash(name), 0700))
}
