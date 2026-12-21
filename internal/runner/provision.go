package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Installing agent CLIs: official packages from the npm registry (no npm
// needed), checked against the registry's sha512, unpacked into a directory
// of their own under WorkDir/tools. CLIs found on the machine are not touched.

var (
	npmRegistry = "https://registry.npmjs.org"
	nodeDist    = "https://nodejs.org/dist"
)

const (
	nodeVersion     = "24.18.0" // for CLIs written in JavaScript, if the machine has no Node >= 20
	maxPackageBytes = 2 << 30
)

var toolVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

func npmArch() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "x64", nil
	case "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("no packages for %s", runtime.GOARCH)
}

func isMusl() bool {
	m, _ := filepath.Glob("/lib/ld-musl-*")
	return runtime.GOOS == "linux" && len(m) > 0
}

// toolPackage is the npm package (and its version) holding a CLI for this platform.
func toolPackage(id, version string) (pkg, ver string, err error) {
	arch, err := npmArch()
	if err != nil {
		return "", "", err
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return "", "", fmt.Errorf("no packages for %s", runtime.GOOS)
	}
	plat := runtime.GOOS + "-" + arch
	switch id {
	case "claude":
		if isMusl() {
			plat += "-musl"
		}
		return "@anthropic-ai/claude-code-" + plat, version, nil
	case "codex":
		return "@openai/codex", version + "-" + plat, nil
	case "copilot":
		if isMusl() {
			plat = "linuxmusl-" + arch
		}
		return "@github/copilot-" + plat, version, nil
	case "gemini":
		return "@google/gemini-cli", version, nil
	case "agy":
		return "", "", errors.New("Antigravity CLI (agy) is not installed from npm; install it on the machine")
	}
	return "", "", fmt.Errorf("unknown backend %q", id)
}

func (r *Runner) toolDir(id, version string) string {
	return filepath.Join(r.cfg.WorkDir, "tools", id, version)
}

// provisionedPath is the entry point of an installed CLI, or "".
func (r *Runner) provisionedPath(id, version string) string {
	if !toolVersionRe.MatchString(version) {
		return ""
	}
	return entryPoint(id, r.toolDir(id, version))
}

func entryPoint(id, dir string) string {
	if id == "gemini" {
		if p := filepath.Join(dir, "bundle", "gemini.js"); isFile(p) {
			return p
		}
		return ""
	}
	bin, found := tools[id].bin, ""
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && d.Name() == bin {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func (r *Runner) provision(id, version string) error {
	if !toolVersionRe.MatchString(version) {
		return fmt.Errorf("bad version %q", version)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	pkg, ver, err := toolPackage(id, version)
	if err != nil {
		return err
	}
	if id == "gemini" && r.nodePath() == "" {
		if err := r.provisionNode(ctx); err != nil {
			return fmt.Errorf("installing Node.js: %w", err)
		}
	}
	var meta struct {
		Dist struct {
			Tarball   string `json:"tarball"`
			Integrity string `json:"integrity"`
		} `json:"dist"`
	}
	b, err := fetch(ctx, npmRegistry+"/"+strings.Replace(pkg, "/", "%2f", 1)+"/"+ver, 4<<20)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		return err
	}
	sum, ok := strings.CutPrefix(meta.Dist.Integrity, "sha512-")
	want, err := base64.StdEncoding.DecodeString(sum)
	if !ok || err != nil || len(want) != sha512.Size {
		return errors.New("the registry has no sha512 for this package")
	}
	if !strings.HasPrefix(meta.Dist.Tarball, npmRegistry+"/") {
		return fmt.Errorf("unexpected download address %s", meta.Dist.Tarball)
	}
	return r.install(ctx, meta.Dist.Tarball, sha512.New(), want, r.toolDir(id, version), func(dir string) error {
		p := entryPoint(id, dir)
		if p == "" {
			return errors.New("the package does not contain the CLI")
		}
		return os.Chmod(p, 0o755)
	})
}

// install downloads a .tar.gz, verifies it, unpacks it without its top
// directory and moves the result to dest in one step.
func (r *Runner) install(ctx context.Context, url string, h hash.Hash, want []byte, dest string, check func(string) error) error {
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	f, err := os.Create(filepath.Join(tmp, "package.tgz"))
	if err != nil {
		return err
	}
	defer f.Close()
	body, err := open(ctx, url)
	if err != nil {
		return err
	}
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, maxPackageBytes+1))
	body.Close()
	if err != nil {
		return err
	}
	if n > maxPackageBytes {
		return errors.New("the package is too large")
	}
	if subtle.ConstantTimeCompare(h.Sum(nil), want) != 1 {
		return errors.New("checksum mismatch, the download was discarded")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	dir := filepath.Join(tmp, "package")
	if err := untar(f, dir); err != nil {
		return err
	}
	if err := check(dir); err != nil {
		return err
	}
	os.RemoveAll(dest)
	return os.Rename(dir, dest)
}

// untar unpacks regular files only: the packages need no links.
func untar(src io.Reader, dir string) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var total int64
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, name, ok := strings.Cut(strings.TrimPrefix(hd.Name, "./"), "/")
		if !ok || name == "" || hd.Typeflag != tar.TypeReg {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("unsafe path %q in the package", hd.Name)
		}
		if total += hd.Size; total > 2*maxPackageBytes {
			return errors.New("the package is too large")
		}
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if hd.Mode&0o111 != 0 {
			mode = 0o755
		}
		out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, tr)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

// nodePath is a Node.js that is recent enough, or "".
func (r *Runner) nodePath() string {
	if p := filepath.Join(r.toolDir("node", nodeVersion), "bin", "node"); isFile(p) {
		return p
	}
	p, err := exec.LookPath("node")
	if err != nil {
		return ""
	}
	major, _, _ := strings.Cut(strings.TrimPrefix(cmdOut(p, "--version"), "v"), ".")
	if v, _ := strconv.Atoi(major); v >= 20 {
		return p
	}
	return ""
}

func (r *Runner) provisionNode(ctx context.Context) error {
	arch, err := npmArch()
	if err != nil {
		return err
	}
	if isMusl() {
		return errors.New("there is no official Node.js build for this system; install Node.js 20 or newer")
	}
	base := nodeDist + "/v" + nodeVersion + "/"
	name := fmt.Sprintf("node-v%s-%s-%s.tar.gz", nodeVersion, runtime.GOOS, arch)
	sums, err := fetch(ctx, base+"SHASUMS256.txt", 1<<20)
	if err != nil {
		return err
	}
	for _, l := range strings.Split(string(sums), "\n") {
		if sum, file, ok := strings.Cut(l, "  "); ok && file == name {
			want, err := hex.DecodeString(sum)
			if err != nil {
				return err
			}
			return r.install(ctx, base+name, sha256.New(), want, r.toolDir("node", nodeVersion), func(dir string) error {
				if !isFile(filepath.Join(dir, "bin", "node")) {
					return errors.New("the archive does not contain node")
				}
				return nil
			})
		}
	}
	return errors.New("no checksum for " + name)
}

func open(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return resp.Body, nil
}

func fetch(ctx context.Context, url string, max int64) ([]byte, error) {
	body, err := open(ctx, url)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(io.LimitReader(body, max))
}
