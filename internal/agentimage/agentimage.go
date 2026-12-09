// Package agentimage builds the image agents run in: a service's toolchain image plus
// git, the corporate CA certificates and Claude Code. The result is cached under a tag
// derived from everything that goes into it, so it is rebuilt exactly when the base
// image, the Claude version, the certificates or this recipe change.
package agentimage

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
)

// packagesStep is added after the recipe only when extra packages are asked for, so an
// image without them is byte for byte what it was before the setting existed.
const packagesStep = `
# Extra system packages (docker.agent_packages), after the certificates are in place.
ARG AGENT_PACKAGES
RUN set -e; \
    if command -v apt-get >/dev/null 2>&1; then \
      apt-get update && apt-get install -y --no-install-recommends $AGENT_PACKAGES \
      && rm -rf /var/lib/apt/lists/*; \
    elif command -v apk >/dev/null 2>&1; then \
      apk add --no-cache $AGENT_PACKAGES; \
    else \
      echo "rig: cannot add $AGENT_PACKAGES to this base image: it has neither apt-get nor apk" >&2; exit 1; \
    fi
`

// PlaywrightVersion is the Playwright release the browsers are fetched with.
const PlaywrightVersion = "1.65.2"

// BrowsersDir is where the browsers sit in the image: a world-readable folder, so the
// agent user (any uid) can launch them.
const BrowsersDir = "/opt/ms-playwright"

// browserPlatform is the Playwright platform whose Linux build runs in an image of the
// given architecture (docker's name for it). The host fetch is told this with
// PLAYWRIGHT_HOST_PLATFORM_OVERRIDE; without it Playwright downloads the build for the
// host's own system (macOS on a Mac), which cannot run in the container. The glibc build
// for Debian 12 is the one the image's Chromium libraries (docs/formats.md) are listed for.
func browserPlatform(arch string) (string, error) {
	switch arch {
	case "arm64":
		return "debian12-arm64", nil
	case "amd64":
		return "debian12-x64", nil
	}
	return "", fmt.Errorf("docker.agent_browsers: no Linux Chromium build for the image architecture %q (arm64 and amd64 have one)", arch)
}

// browsersStep is added only when browsers are asked for. The browsers were fetched on
// the host into the build context (the image has no Node, and Playwright has no apt
// package for arm64), already world-readable: a chmod here would copy every file into a
// second layer.
const browsersStep = `
# Playwright browsers (docker.agent_browsers), fetched on the host at build.
COPY ms-playwright/ ` + BrowsersDir + `/
ENV PLAYWRIGHT_BROWSERS_PATH=` + BrowsersDir + `
`

// Runner runs a host command with extra environment variables.
type Runner func(ctx context.Context, env []string, name string, args ...string) error

func execRunner(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

//go:embed Dockerfile
var dockerfile []byte

type Builder struct {
	d             docker.Docker
	claudeVersion string
	certs         []string
	packages      []string // extra system packages, sorted and without duplicates
	browsers      []string // Playwright browsers fetched on the host, sorted and without duplicates
	run           Runner   // runs the fetch on the host

	mu sync.Mutex // one build at a time, so two tickets starting together do not both build
}

// New returns a Builder. claudeVersion is what the installer is asked for ("latest"
// when empty); certs are PEM files baked into the image's trust store.
func New(d docker.Docker, claudeVersion string, certs []string) *Builder {
	if claudeVersion == "" {
		claudeVersion = "latest"
	}
	return &Builder{d: d, claudeVersion: claudeVersion, certs: certs}
}

// WithPackages sets the extra system packages installed into the image (the vessel's
// docker.agent_packages). Order and repeats do not matter. It returns b.
func (b *Builder) WithPackages(pkgs []string) *Builder {
	seen := map[string]bool{}
	b.packages = nil
	for _, p := range pkgs {
		if !seen[p] {
			seen[p] = true
			b.packages = append(b.packages, p)
		}
	}
	sort.Strings(b.packages)
	return b
}

// WithBrowsers sets the Playwright browsers fetched on the host when the image is built
// (the vessel's docker.agent_browsers). It returns b.
func (b *Builder) WithBrowsers(names []string) *Builder {
	seen := map[string]bool{}
	b.browsers = nil
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			b.browsers = append(b.browsers, n)
		}
	}
	sort.Strings(b.browsers)
	return b
}

// WithRunner replaces how host commands run (tests do not run npx).
func (b *Builder) WithRunner(r Runner) *Builder {
	b.run = r
	return b
}

// fetchBrowsers downloads the browsers into dir on the host, then makes everything in
// it readable (and directories searchable) by everyone: chmod -R a+rX.
func (b *Builder) fetchBrowsers(ctx context.Context, dir, platform string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	run := b.run
	if run == nil {
		if _, err := exec.LookPath("npx"); err != nil {
			return errors.New("docker.agent_browsers: fetching the browsers needs Node (npx) on this machine, which was not found")
		}
		run = execRunner
	}
	args := append([]string{"playwright@" + PlaywrightVersion, "install"}, b.browsers...)
	if err := run(ctx, []string{"PLAYWRIGHT_BROWSERS_PATH=" + dir, "PLAYWRIGHT_HOST_PLATFORM_OVERRIDE=" + platform}, "npx", args...); err != nil {
		return fmt.Errorf("fetch the browsers on the host (needs Node and network access): %w", err)
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return err
		}
		mode := info.Mode().Perm() | 0o444
		if info.IsDir() || info.Mode().Perm()&0o111 != 0 {
			mode |= 0o111
		}
		return os.Chmod(p, mode)
	})
}

// Info says which agent image a base gets and whether it exists yet.
type Info struct {
	Base     string
	Tag      string
	Built    bool
	Packages []string
	Browsers []string
}

// Status reports the image for base without building it.
// It does not take the build lock: a build takes minutes and status must stay a cheap
// read. plan only reads fields fixed before the builder is shared.
func (b *Builder) Status(ctx context.Context, base string) (Info, error) {
	tag, _, _, _, err := b.plan(ctx, base)
	if err != nil {
		return Info{}, err
	}
	ok, err := b.d.ImageExists(ctx, tag)
	if err != nil {
		return Info{}, err
	}
	return Info{Base: base, Tag: tag, Built: ok, Packages: append([]string(nil), b.packages...), Browsers: append([]string(nil), b.browsers...)}, nil
}

// recipe is the Dockerfile text: the embedded one, with the package step when asked.
func (b *Builder) recipe() []byte {
	r := append([]byte(nil), dockerfile...)
	if len(b.packages) > 0 {
		r = append(r, packagesStep...)
	}
	if len(b.browsers) > 0 {
		r = append(r, browsersStep...)
	}
	return r
}

// plan reads the certificates and works out the tag everything that goes into the image
// leads to.
func (b *Builder) plan(ctx context.Context, base string) (tag string, recipe []byte, certData [][]byte, platform string, err error) {
	if base == "" {
		return "", nil, nil, "", errors.New("an agent image needs a base image")
	}
	for _, p := range b.packages {
		if !config.ValidPackageName(p) {
			return "", nil, nil, "", fmt.Errorf("docker.agent_packages: %q is not a package name", p)
		}
	}
	certData = make([][]byte, len(b.certs))
	for i, path := range b.certs {
		if certData[i], err = os.ReadFile(path); err != nil {
			return "", nil, nil, "", fmt.Errorf("read CA certificate %s: %w", path, err)
		}
	}

	// A base that is not local yet is pulled by the build; until then it is known by name.
	baseID, err := b.d.ImageID(ctx, base)
	if errors.Is(err, docker.ErrNotFound) {
		baseID, err = "ref:"+base, nil
	}
	if err != nil {
		return "", nil, nil, "", fmt.Errorf("inspect the base image %s: %w", base, err)
	}

	if len(b.browsers) > 0 {
		arch, err := b.d.ImageArch(ctx, base)
		if err != nil {
			return "", nil, nil, "", fmt.Errorf("find the architecture of %s: %w", base, err)
		}
		if platform, err = browserPlatform(arch); err != nil {
			return "", nil, nil, "", err
		}
	}

	recipe = b.recipe()
	h := sha256.New()
	for _, part := range [][]byte{[]byte(baseID), []byte(b.claudeVersion), recipe} {
		h.Write([]byte(fmt.Sprintf("%d:", len(part))))
		h.Write(part)
	}
	for _, c := range certData {
		h.Write([]byte(fmt.Sprintf("%d:", len(c))))
		h.Write(c)
	}
	if len(b.packages) > 0 {
		list := strings.Join(b.packages, " ")
		h.Write([]byte(fmt.Sprintf("packages %d:%s", len(list), list)))
	}
	if len(b.browsers) > 0 {
		list := strings.Join(b.browsers, " ")
		h.Write([]byte(fmt.Sprintf("browsers playwright@%s %s %d:%s", PlaywrightVersion, platform, len(list), list)))
	}
	return "rig-agent:" + hex.EncodeToString(h.Sum(nil))[:12], recipe, certData, platform, nil
}

// Ensure returns the tag of the agent image for base, building it first if it does not
// exist yet.
func (b *Builder) Ensure(ctx context.Context, base string) (tag string, built bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	tag, recipe, certData, platform, err := b.plan(ctx, base)
	if err != nil {
		return "", false, err
	}

	if ok, err := b.d.ImageExists(ctx, tag); err != nil {
		return "", false, err
	} else if ok {
		return tag, false, nil
	}

	dir, err := os.MkdirTemp("", "rig-agent-image")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), recipe, 0o600); err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "certs"), 0o700); err != nil {
		return "", false, err
	}
	// update-ca-certificates only takes files ending in .crt.
	os.WriteFile(filepath.Join(dir, "certs", "keep"), nil, 0o600)
	for i, c := range certData {
		if err := os.WriteFile(filepath.Join(dir, "certs", fmt.Sprintf("rig-extra-%d.crt", i)), c, 0o600); err != nil {
			return "", false, err
		}
	}

	if len(b.browsers) > 0 {
		if err := b.fetchBrowsers(ctx, filepath.Join(dir, "ms-playwright"), platform); err != nil {
			return "", false, err
		}
	}

	args := map[string]string{"BASE": base, "CLAUDE_VERSION": b.claudeVersion}
	labels := map[string]string{docker.LabelRole: docker.RoleAgent, "rig.agent-image": "1"}
	if len(b.packages) > 0 {
		list := strings.Join(b.packages, " ")
		args["AGENT_PACKAGES"], labels["rig.agent-packages"] = list, list
	}
	if len(b.browsers) > 0 {
		labels["rig.agent-browsers"] = strings.Join(b.browsers, " ")
	}
	err = b.d.BuildImage(ctx, docker.BuildSpec{Tag: tag, ContextDir: dir, Args: args, Labels: labels})
	if err != nil {
		hint := ""
		if len(b.certs) == 0 {
			hint = "\nrig hint: if this network inspects TLS (a corporate proxy), set docker.extra_ca_certs in the rig config to the proxy's root certificate so the image can download packages"
		}
		return "", false, fmt.Errorf("build the agent image on %s: %w%s", base, err, hint)
	}
	return tag, true, nil
}
