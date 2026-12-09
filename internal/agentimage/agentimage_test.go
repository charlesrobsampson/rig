package agentimage_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/charlesrobsampson/rig/internal/agentimage"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

var ctx = context.Background()

func fake(t *testing.T) *testkit.FakeDocker {
	t.Helper()
	d := testkit.NewFakeDocker()
	d.AddImage("golang:1.24")
	return d
}

func ensure(t *testing.T, b *agentimage.Builder, base string) (string, bool) {
	t.Helper()
	tag, built, err := b.Ensure(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	return tag, built
}

func TestTheImageIsBuiltOnceAndReused(t *testing.T) {
	d := fake(t)
	b := agentimage.New(d, "", nil)
	tag, built := ensure(t, b, "golang:1.24")
	if !built || !strings.HasPrefix(tag, "rig-agent:") || len(tag) != len("rig-agent:")+12 {
		t.Fatalf("tag = %q, built = %v", tag, built)
	}
	again, builtAgain := ensure(t, b, "golang:1.24")
	if builtAgain || again != tag {
		t.Errorf("second Ensure = %q, built %v; want the cached image", again, builtAgain)
	}
	if n := len(d.Builds()); n != 1 {
		t.Errorf("%d builds, want 1", n)
	}
	if ok, _ := d.ImageExists(ctx, tag); !ok {
		t.Error("the tagged image does not exist")
	}
}

func TestTheTagFollowsEverythingThatGoesIntoTheImage(t *testing.T) {
	cert := filepath.Join(t.TempDir(), "corp.pem")
	os.WriteFile(cert, []byte("CERT-ONE"), 0o600)
	d := fake(t)
	d.AddImage("golang:1.23")
	base := agentimage.New(d, "1.0.0", []string{cert})
	tagBase, _ := ensure(t, base, "golang:1.24")

	tests := []struct {
		name string
		tag  func() string
	}{
		{"another base image", func() string { tag, _ := ensure(t, base, "golang:1.23"); return tag }},
		{"another Claude version", func() string {
			tag, _ := ensure(t, agentimage.New(d, "1.0.1", []string{cert}), "golang:1.24")
			return tag
		}},
		{"no certificate", func() string { tag, _ := ensure(t, agentimage.New(d, "1.0.0", nil), "golang:1.24"); return tag }},
		{"a changed certificate", func() string {
			os.WriteFile(cert, []byte("CERT-TWO"), 0o600)
			defer os.WriteFile(cert, []byte("CERT-ONE"), 0o600)
			tag, _ := ensure(t, agentimage.New(d, "1.0.0", []string{cert}), "golang:1.24")
			return tag
		}},
		{"the base tag moving to a new image", func() string {
			d.BuildImage(ctx, docker.BuildSpec{Tag: "golang:1.24", ContextDir: dockerfileDir(t)}) // same tag, new content
			tag, _ := ensure(t, base, "golang:1.24")
			return tag
		}},
	}
	seen := map[string]string{tagBase: "the original"}
	for _, tt := range tests {
		tag := tt.tag()
		if prev, dup := seen[tag]; dup {
			t.Errorf("%s produced the same tag as %s: %s", tt.name, prev, tag)
		}
		seen[tag] = tt.name
	}
	if same, _ := ensure(t, agentimage.New(d, "1.0.0", []string{cert}), "golang:1.23"); same == "" {
		t.Fatal("unreachable")
	}
}

func dockerfileDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o600)
	return dir
}

func TestTheBuildContextHasTheRecipeAndTheCertificates(t *testing.T) {
	cert := filepath.Join(t.TempDir(), "zscaler.pem")
	os.WriteFile(cert, []byte("-----BEGIN CERTIFICATE-----\nXYZ\n"), 0o600)
	d := fake(t)
	var spec docker.BuildSpec
	var recipe string
	var certs []string
	d.OnBuild(func(s docker.BuildSpec) error {
		spec = s
		raw, _ := os.ReadFile(filepath.Join(s.ContextDir, "Dockerfile"))
		recipe = string(raw)
		entries, _ := os.ReadDir(filepath.Join(s.ContextDir, "certs"))
		for _, e := range entries {
			content, _ := os.ReadFile(filepath.Join(s.ContextDir, "certs", e.Name()))
			certs = append(certs, e.Name()+"="+string(content))
		}
		return nil
	})
	ensure(t, agentimage.New(d, "1.2.3", []string{cert}), "golang:1.24")

	if spec.Args["BASE"] != "golang:1.24" || spec.Args["CLAUDE_VERSION"] != "1.2.3" {
		t.Errorf("build args = %v", spec.Args)
	}
	if spec.Labels["rig.role"] != "agent" || spec.Dockerfile != "" {
		t.Errorf("spec = %+v", spec)
	}
	if strings.Index(recipe, "COPY certs/") > strings.Index(recipe, "apt-get install") {
		t.Error("the certificates must be in place before packages are downloaded")
	}
	for _, want := range []string{"ARG BASE", "FROM ${BASE}", "apt-get", "apk add", "update-ca-certificates", "claude.ai/install.sh", "command -v claude", "ENV HOME=/home/agent", "WORKDIR /work", "ripgrep"} {
		if !strings.Contains(recipe, want) {
			t.Errorf("the recipe lacks %q", want)
		}
	}
	if strings.Join(certs, "|") != "keep=|rig-extra-0.crt=-----BEGIN CERTIFICATE-----\nXYZ\n" {
		t.Errorf("certs in the context = %q (update-ca-certificates needs the .crt extension)", certs)
	}
	if _, err := os.Stat(spec.ContextDir); !os.IsNotExist(err) {
		t.Error("the temporary build context was not removed")
	}
}

func TestAMissingCertificateOrBaseOrFailedBuildIsAClearError(t *testing.T) {
	d := fake(t)
	if _, _, err := agentimage.New(d, "", []string{"/no/such/ca.pem"}).Ensure(ctx, "golang:1.24"); err == nil || !strings.Contains(err.Error(), "/no/such/ca.pem") {
		t.Errorf("missing cert: %v", err)
	}
	if _, _, err := agentimage.New(d, "", nil).Ensure(ctx, ""); err == nil {
		t.Error("an empty base was accepted")
	}
	d.OnBuild(func(docker.BuildSpec) error { return errors.New("apk: no such package") })
	_, _, err := agentimage.New(d, "", nil).Ensure(ctx, "golang:1.24")
	if err == nil || !strings.Contains(err.Error(), "golang:1.24") || !strings.Contains(err.Error(), "no such package") || !strings.Contains(err.Error(), "docker.extra_ca_certs") {
		t.Errorf("failed build without certificates: %v (want a hint about docker.extra_ca_certs)", err)
	}
	cert := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(cert, []byte("CERT"), 0o600)
	_, _, err = agentimage.New(d, "", []string{cert}).Ensure(ctx, "golang:1.24")
	if err == nil || strings.Contains(err.Error(), "docker.extra_ca_certs") {
		t.Errorf("failed build with certificates configured: %v (the hint would not help)", err)
	}
	d.Down(errors.New("daemon stopped"))
	if _, _, err := agentimage.New(d, "", nil).Ensure(ctx, "golang:1.24"); !errors.Is(err, docker.ErrUnavailable) {
		t.Errorf("docker down: %v", err)
	}
}

func TestABaseThatIsNotLocalYetIsPulledByTheBuild(t *testing.T) {
	d := testkit.NewFakeDocker() // knows no images
	tag, built, err := agentimage.New(d, "", nil).Ensure(ctx, "alpine:3.22")
	if err != nil || !built || tag == "" {
		t.Fatalf("Ensure = %q, %v, %v", tag, built, err)
	}
	again, builtAgain, _ := agentimage.New(d, "", nil).Ensure(ctx, "alpine:3.22")
	if again != tag || builtAgain {
		t.Errorf("a second Ensure = %q (built %v), want the cached %q", again, builtAgain, tag)
	}
}

func TestConcurrentEnsuresBuildOnce(t *testing.T) {
	d := fake(t)
	b := agentimage.New(d, "", nil)
	var wg sync.WaitGroup
	tags := make([]string, 8)
	for i := range tags {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tags[i], _, _ = b.Ensure(ctx, "golang:1.24")
		}()
	}
	wg.Wait()
	if n := len(d.Builds()); n != 1 {
		t.Errorf("%d builds for eight concurrent callers, want 1", n)
	}
	for _, tag := range tags {
		if tag != tags[0] || tag == "" {
			t.Errorf("tags = %v", tags)
			break
		}
	}
}

func TestTheBuiltRecipeInstallsTmuxOnBothPackageManagers(t *testing.T) {
	d := fake(t)
	var recipe string
	d.OnBuild(func(spec docker.BuildSpec) error {
		raw, err := os.ReadFile(filepath.Join(spec.ContextDir, "Dockerfile"))
		recipe = string(raw)
		return err
	})
	ensure(t, agentimage.New(d, "", nil), "golang:1.24")
	// Join continuation lines, drop comments, then look at each install command's words.
	var cmds []string
	for _, l := range strings.Split(strings.ReplaceAll(recipe, "\\\n", " "), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			cmds = append(cmds, l)
		}
	}
	for _, install := range []string{"apt-get install", "apk add"} {
		found := false
		for _, c := range cmds {
			_, after, ok := strings.Cut(c, install)
			if !ok {
				continue
			}
			found = true
			// The command ends at the first separator or shell keyword.
			for _, end := range []string{";", "&&", " elif ", " else ", " fi"} {
				if i := strings.Index(after, end); i >= 0 {
					after = after[:i]
				}
			}
			words := strings.FieldsFunc(after, func(r rune) bool { return r == ' ' || r == ';' || r == '&' })
			has := false
			for _, w := range words {
				has = has || w == "tmux"
			}
			if !has {
				t.Errorf("%q does not install tmux: %s", install, c)
			}
		}
		if !found {
			t.Errorf("the recipe has no %q command", install)
		}
	}
}

// recipeOf builds with the fake docker and returns the Dockerfile text and the spec.
func recipeOf(t *testing.T, b *agentimage.Builder, d *testkit.FakeDocker) (string, docker.BuildSpec) {
	t.Helper()
	var recipe string
	var spec docker.BuildSpec
	d.OnBuild(func(s docker.BuildSpec) error {
		spec = s
		raw, err := os.ReadFile(filepath.Join(s.ContextDir, "Dockerfile"))
		recipe = string(raw)
		return err
	})
	ensure(t, b, "golang:1.24")
	return recipe, spec
}

func TestExtraPackagesAreInstalledWhenTheImageIsBuilt(t *testing.T) {
	d := fake(t)
	b := agentimage.New(d, "", nil).WithPackages([]string{"libnss3", "libgbm1", "libasound2", "libnss3"})
	recipe, spec := recipeOf(t, b, d)
	if spec.Args["AGENT_PACKAGES"] != "libasound2 libgbm1 libnss3" {
		t.Errorf("AGENT_PACKAGES = %q, want the sorted, deduplicated names", spec.Args["AGENT_PACKAGES"])
	}
	if spec.Labels["rig.agent-packages"] != "libasound2 libgbm1 libnss3" {
		t.Errorf("labels = %v", spec.Labels)
	}
	flat := strings.ReplaceAll(recipe, "\\\n", " ")
	for _, want := range []string{"ARG AGENT_PACKAGES", "apt-get install -y --no-install-recommends $AGENT_PACKAGES", "apk add --no-cache $AGENT_PACKAGES"} {
		if !strings.Contains(flat, want) {
			t.Errorf("the recipe lacks %q:\n%s", want, recipe)
		}
	}
	if strings.Index(recipe, "COPY certs/") > strings.Index(recipe, "ARG AGENT_PACKAGES") {
		t.Error("the certificates must be in place before the extra packages are downloaded")
	}
}

func TestWithoutExtraPackagesTheImageIsUnchanged(t *testing.T) {
	d := fake(t)
	recipe, spec := recipeOf(t, agentimage.New(d, "", nil), d)
	if strings.Contains(recipe, "AGENT_PACKAGES") {
		t.Errorf("the recipe mentions the setting without it:\n%s", recipe)
	}
	if _, ok := spec.Args["AGENT_PACKAGES"]; ok {
		t.Errorf("build args = %v", spec.Args)
	}
	if _, ok := spec.Labels["rig.agent-packages"]; ok {
		t.Errorf("labels = %v", spec.Labels)
	}
	raw, _ := os.ReadFile("Dockerfile")
	if recipe != string(raw) {
		t.Error("the recipe is not the embedded Dockerfile byte for byte")
	}
	// The tag formula for no packages is what it was before the setting existed: a
	// change here rebuilds every agent image. (If the Dockerfile itself is edited on
	// purpose, this literal moves with it.)
	if tag, _ := ensure(t, agentimage.New(fake(t), "", nil), "golang:1.24"); tag != "rig-agent:94db9e35ccc9" {
		t.Errorf("tag without packages = %s, want rig-agent:94db9e35ccc9, the tag from before the setting", tag)
	}
	// An empty list is the same image, with the same tag, as no list.
	d2 := fake(t)
	a, _ := ensure(t, agentimage.New(d2, "", nil), "golang:1.24")
	b, _ := ensure(t, agentimage.New(d2, "", nil).WithPackages([]string{}), "golang:1.24")
	if a != b {
		t.Errorf("tags %s and %s differ for no packages", a, b)
	}
}

func TestThePackageListMovesTheTagButItsOrderDoesNot(t *testing.T) {
	d := fake(t)
	none, _ := ensure(t, agentimage.New(d, "", nil), "golang:1.24")
	ab, _ := ensure(t, agentimage.New(d, "", nil).WithPackages([]string{"a", "b"}), "golang:1.24")
	ba, _ := ensure(t, agentimage.New(d, "", nil).WithPackages([]string{"b", "a", "a"}), "golang:1.24")
	c, _ := ensure(t, agentimage.New(d, "", nil).WithPackages([]string{"a", "c"}), "golang:1.24")
	if ab != ba {
		t.Errorf("order changed the tag: %s %s", ab, ba)
	}
	if ab == none || c == none || c == ab {
		t.Errorf("tags: none %s, ab %s, ac %s", none, ab, c)
	}
}

func TestAPackageNameThatCouldAddToTheCommandIsRefused(t *testing.T) {
	d := fake(t)
	for _, name := range []string{"", "a b", "x;y", "$(id)", "-y", "a*"} {
		_, _, err := agentimage.New(d, "", nil).WithPackages([]string{name}).Ensure(ctx, "golang:1.24")
		if err == nil || !strings.Contains(err.Error(), "package") {
			t.Errorf("name %q: err = %v", name, err)
		}
	}
	if n := len(d.Builds()); n != 0 {
		t.Errorf("%d builds, want none", n)
	}
}

func TestStatusSaysWhetherTheImageWithThePackagesExistsWithoutBuilding(t *testing.T) {
	d := fake(t)
	b := agentimage.New(d, "", nil).WithPackages([]string{"libnss3"})
	st, err := b.Status(ctx, "golang:1.24")
	if err != nil {
		t.Fatal(err)
	}
	if st.Built || st.Base != "golang:1.24" || st.Tag == "" || len(st.Packages) != 1 || st.Packages[0] != "libnss3" {
		t.Errorf("before the build: %+v", st)
	}
	if n := len(d.Builds()); n != 0 {
		t.Fatalf("Status built %d images", n)
	}
	tag, _ := ensure(t, b, "golang:1.24")
	st, err = b.Status(ctx, "golang:1.24")
	if err != nil || !st.Built || st.Tag != tag {
		t.Errorf("after the build: %+v, %v (tag %s)", st, err, tag)
	}
	d.Down(errors.New("daemon stopped"))
	if _, err := b.Status(ctx, "golang:1.24"); !errors.Is(err, docker.ErrUnavailable) {
		t.Errorf("docker down: %v", err)
	}
}

// slowBuild stands in for Docker with a build that waits, outside the fake's own lock.
type slowBuild struct {
	docker.Docker
	building, release chan struct{}
}

func (s slowBuild) BuildImage(ctx context.Context, spec docker.BuildSpec) error {
	close(s.building)
	<-s.release
	return s.Docker.BuildImage(ctx, spec)
}

func TestStatusDoesNotWaitForABuild(t *testing.T) {
	sd := slowBuild{Docker: fake(t), building: make(chan struct{}), release: make(chan struct{})}
	b := agentimage.New(sd, "", nil).WithPackages([]string{"libnss3"})
	done := make(chan struct{})
	go func() { defer close(done); b.Ensure(ctx, "golang:1.24") }()
	<-sd.building
	st, err := b.Status(ctx, "golang:1.24") // would hang on the build lock
	close(sd.release)
	<-done
	if err != nil || st.Built {
		t.Errorf("status during the build: %+v, %v", st, err)
	}
}

// fakeFetch is a Runner that records its calls and writes what Playwright would: a file
// only its owner can read, in a folder only its owner can search.
type fakeFetch struct {
	calls [][]string
	err   error
}

func (f *fakeFetch) run(_ context.Context, env []string, name string, args ...string) error {
	f.calls = append(f.calls, append(append([]string{}, env...), append([]string{name}, args...)...))
	if f.err != nil {
		return f.err
	}
	dir := strings.TrimPrefix(env[0], "PLAYWRIGHT_BROWSERS_PATH=")
	if err := os.MkdirAll(filepath.Join(dir, "chromium_headless_shell-1"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "chromium_headless_shell-1", "headless_shell"), []byte("x"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "chromium_headless_shell-1", "data"), []byte("x"), 0o600)
}

func TestBrowsersAreFetchedOnTheHostAndCopiedIntoTheImage(t *testing.T) {
	d := fake(t)
	f := &fakeFetch{}
	var perms = map[string]os.FileMode{}
	var recipe string
	d.OnBuild(func(spec docker.BuildSpec) error {
		raw, _ := os.ReadFile(filepath.Join(spec.ContextDir, "Dockerfile"))
		recipe = string(raw)
		root := filepath.Join(spec.ContextDir, "ms-playwright")
		return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				rel, _ := filepath.Rel(root, p)
				perms[rel] = info.Mode().Perm()
			}
			return err
		})
	})
	b := agentimage.New(d, "", nil).WithPackages([]string{"libnss3"}).WithBrowsers([]string{"chromium-headless-shell"}).WithRunner(f.run)
	ensure(t, b, "golang:1.24")

	if len(f.calls) != 1 {
		t.Fatalf("fetch calls = %v", f.calls)
	}
	c := f.calls[0]
	if !strings.HasPrefix(c[0], "PLAYWRIGHT_BROWSERS_PATH=") || !strings.HasSuffix(c[0], "/ms-playwright") {
		t.Errorf("env = %q", c[0])
	}
	if c[1] != "PLAYWRIGHT_HOST_PLATFORM_OVERRIDE=debian12-x64" {
		t.Errorf("platform env = %q", c[1])
	}
	if got := strings.Join(c[2:], " "); got != "npx playwright@1.65.2 install chromium-headless-shell" {
		t.Errorf("command = %q", got)
	}
	// chmod -R a+rX: everything readable, directories and programs searchable.
	for rel, want := range map[string]os.FileMode{".": 0o755, "chromium_headless_shell-1": 0o755, "chromium_headless_shell-1/headless_shell": 0o755, "chromium_headless_shell-1/data": 0o644} {
		if perms[rel] != want {
			t.Errorf("mode of %s = %v, want %v", rel, perms[rel], want)
		}
	}
	for _, want := range []string{"ARG AGENT_PACKAGES", "COPY ms-playwright/ /opt/ms-playwright/", "ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright"} {
		if !strings.Contains(recipe, want) {
			t.Errorf("the recipe lacks %q:\n%s", want, recipe)
		}
	}
	if strings.Contains(recipe, "chmod -R") && strings.Contains(recipe[strings.Index(recipe, "ms-playwright"):], "chmod") {
		t.Error("the image must not chmod the browsers again: it doubles their layer")
	}
}

func TestWithoutBrowsersNothingIsFetchedAndTheImageIsUnchanged(t *testing.T) {
	d := fake(t)
	f := &fakeFetch{}
	base := agentimage.New(d, "", nil)
	recipe, spec := recipeOf(t, base.WithRunner(f.run), d)
	if len(f.calls) != 0 || strings.Contains(recipe, "ms-playwright") || strings.Contains(recipe, "PLAYWRIGHT") {
		t.Errorf("calls %v, recipe:\n%s", f.calls, recipe)
	}
	if _, ok := spec.Labels["rig.agent-browsers"]; ok {
		t.Errorf("labels = %v", spec.Labels)
	}
	empty := agentimage.New(d, "", nil).WithBrowsers(nil)
	t1, _ := ensure(t, base, "golang:1.24")
	t2, _ := ensure(t, empty, "golang:1.24")
	if t1 != t2 {
		t.Errorf("tags differ: %s %s", t1, t2)
	}
}

func TestTheBrowserListMovesTheTagButItsOrderDoesNotAndAnExistingImageIsNotFetchedAgain(t *testing.T) {
	d := fake(t)
	f := &fakeFetch{}
	mk := func(names ...string) *agentimage.Builder {
		return agentimage.New(d, "", nil).WithBrowsers(names).WithRunner(f.run)
	}
	plain, _ := ensure(t, agentimage.New(d, "", nil), "golang:1.24")
	a, built := ensure(t, mk("chromium", "chromium-headless-shell"), "golang:1.24")
	b, built2 := ensure(t, mk("chromium-headless-shell", "chromium", "chromium"), "golang:1.24")
	if a == plain || a != b || !built || built2 {
		t.Errorf("tags %s %s %s, built %v %v", plain, a, b, built, built2)
	}
	if len(f.calls) != 1 {
		t.Errorf("fetches = %d, want 1 (the second image existed)", len(f.calls))
	}
	if c, _ := ensure(t, mk("chromium"), "golang:1.24"); c == a {
		t.Error("a different browser list kept the tag")
	}
}

func TestAFailedFetchIsAClearErrorAndBuildsNothing(t *testing.T) {
	d := fake(t)
	f := &fakeFetch{err: errors.New("getaddrinfo ENOTFOUND cdn.playwright.dev")}
	built := false
	d.OnBuild(func(docker.BuildSpec) error { built = true; return nil })
	_, _, err := agentimage.New(d, "", nil).WithBrowsers([]string{"chromium"}).WithRunner(f.run).Ensure(ctx, "golang:1.24")
	if err == nil || !strings.Contains(err.Error(), "ENOTFOUND") || !strings.Contains(err.Error(), "Node") || built {
		t.Errorf("err = %v, built %v", err, built)
	}
}

func TestStatusSaysWhichBrowsersAreAskedFor(t *testing.T) {
	d := fake(t)
	info, err := agentimage.New(d, "", nil).WithBrowsers([]string{"chromium"}).Status(ctx, "golang:1.24")
	if err != nil || len(info.Browsers) != 1 || info.Browsers[0] != "chromium" {
		t.Errorf("info = %+v, %v", info, err)
	}
}

func TestTheFetchIsForTheImagesPlatform(t *testing.T) {
	for arch, want := range map[string]string{"arm64": "debian12-arm64", "amd64": "debian12-x64"} {
		d := fake(t)
		d.SetArch(arch)
		f := &fakeFetch{}
		ensure(t, agentimage.New(d, "", nil).WithBrowsers([]string{"chromium"}).WithRunner(f.run), "golang:1.24")
		if len(f.calls) != 1 || f.calls[0][1] != "PLAYWRIGHT_HOST_PLATFORM_OVERRIDE="+want {
			t.Errorf("%s: fetch = %v, want the override %s", arch, f.calls, want)
		}
	}
}

func TestTheImagesPlatformIsPartOfTheTag(t *testing.T) {
	tagFor := func(arch string) string {
		d := fake(t)
		d.SetArch(arch)
		st, err := agentimage.New(d, "", nil).WithBrowsers([]string{"chromium"}).Status(ctx, "golang:1.24")
		if err != nil {
			t.Fatal(err)
		}
		return st.Tag
	}
	if tagFor("arm64") == tagFor("amd64") {
		t.Error("the tag is the same for arm64 and amd64")
	}
}

func TestAnArchitectureWithoutALinuxChromiumFails(t *testing.T) {
	d := fake(t)
	d.SetArch("riscv64")
	f := &fakeFetch{}
	_, _, err := agentimage.New(d, "", nil).WithBrowsers([]string{"chromium"}).WithRunner(f.run).Ensure(ctx, "golang:1.24")
	if err == nil || !strings.Contains(err.Error(), "riscv64") || len(f.calls) != 0 {
		t.Errorf("err = %v, calls = %v", err, f.calls)
	}
}

func TestWithoutBrowsersTheArchitectureIsNotAsked(t *testing.T) {
	d := fake(t)
	d.SetArch("riscv64")
	if _, err := agentimage.New(d, "", nil).Status(ctx, "golang:1.24"); err != nil {
		t.Errorf("status without browsers: %v", err)
	}
}
