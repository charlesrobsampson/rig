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
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/charlesrobsampson/rig/internal/docker"
)

// packageName is what a package name may look like; docker.agent_packages is checked the
// same way when the config is read.
var packageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_:=~-]*$`)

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

//go:embed Dockerfile
var dockerfile []byte

type Builder struct {
	d             docker.Docker
	claudeVersion string
	certs         []string
	packages      []string // extra system packages, sorted and without duplicates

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

// Info says which agent image a base gets and whether it exists yet.
type Info struct {
	Base     string
	Tag      string
	Built    bool
	Packages []string
}

// Status reports the image for base without building it.
func (b *Builder) Status(ctx context.Context, base string) (Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tag, _, _, err := b.plan(ctx, base)
	if err != nil {
		return Info{}, err
	}
	ok, err := b.d.ImageExists(ctx, tag)
	if err != nil {
		return Info{}, err
	}
	return Info{Base: base, Tag: tag, Built: ok, Packages: append([]string(nil), b.packages...)}, nil
}

// recipe is the Dockerfile text: the embedded one, with the package step when asked.
func (b *Builder) recipe() []byte {
	if len(b.packages) == 0 {
		return dockerfile
	}
	return append(append([]byte(nil), dockerfile...), packagesStep...)
}

// plan reads the certificates and works out the tag everything that goes into the image
// leads to.
func (b *Builder) plan(ctx context.Context, base string) (tag string, recipe []byte, certData [][]byte, err error) {
	if base == "" {
		return "", nil, nil, errors.New("an agent image needs a base image")
	}
	for _, p := range b.packages {
		if !packageName.MatchString(p) {
			return "", nil, nil, fmt.Errorf("docker.agent_packages: %q is not a package name", p)
		}
	}
	certData = make([][]byte, len(b.certs))
	for i, path := range b.certs {
		if certData[i], err = os.ReadFile(path); err != nil {
			return "", nil, nil, fmt.Errorf("read CA certificate %s: %w", path, err)
		}
	}

	// A base that is not local yet is pulled by the build; until then it is known by name.
	baseID, err := b.d.ImageID(ctx, base)
	if errors.Is(err, docker.ErrNotFound) {
		baseID, err = "ref:"+base, nil
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("inspect the base image %s: %w", base, err)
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
	return "rig-agent:" + hex.EncodeToString(h.Sum(nil))[:12], recipe, certData, nil
}

// Ensure returns the tag of the agent image for base, building it first if it does not
// exist yet.
func (b *Builder) Ensure(ctx context.Context, base string) (tag string, built bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	tag, recipe, certData, err := b.plan(ctx, base)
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

	args := map[string]string{"BASE": base, "CLAUDE_VERSION": b.claudeVersion}
	labels := map[string]string{docker.LabelRole: docker.RoleAgent, "rig.agent-image": "1"}
	if len(b.packages) > 0 {
		list := strings.Join(b.packages, " ")
		args["AGENT_PACKAGES"], labels["rig.agent-packages"] = list, list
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
