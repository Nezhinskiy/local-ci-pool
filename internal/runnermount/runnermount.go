// Package runnermount builds the read-only runner tree every job container
// mounts. The tree is an image, local-ci-pool/runner:<version>, built FROM scratch
// from the actions/runner release tarball plus the pool's entrypoint, and it is
// mounted with an image mount. The tarball is verified against both hashes
// GitHub publishes before anything is built.
package runnermount

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/Nezhinskiy/local-ci-pool/internal/dockerutil"
	"github.com/Nezhinskiy/local-ci-pool/internal/github"
	"github.com/Nezhinskiy/local-ci-pool/runner"
)

const (
	// Repository is the image repository of the runner trees. Job images
	// are local-ci/<identity>, so no repository name can reach it.
	Repository = "local-ci-pool/runner"
	// oldRepository held the trees before, next to the job images, where the
	// job images of a repository named runner collided with them. Prune
	// removes the trees left there.
	oldRepository = "local-ci/runner"
	// Target is where a job container sees the tree.
	Target = "/opt/local-ci"

	labelRunnerSHA     = "local-ci-pool.runner-sha256"
	labelEntrypointSHA = "local-ci-pool.entrypoint-sha256"
	labelParkSHA       = "local-ci-pool.park-sha256"
	dockerfileName     = "Dockerfile.local-ci"
	dockerfileBody     = "FROM scratch\nCOPY . /\n"
	dockerignoreBody   = dockerfileName + "\n.dockerignore\n"
)

// downloadTimeout bounds the whole tarball download (about 190 MB); a variable so
// tests can shorten it.
var downloadTimeout = 20 * time.Minute

// Docker is the part of the Docker API this package uses. *client.Client
// satisfies it.
type Docker interface {
	ImageInspect(ctx context.Context, imageID string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImageBuild(ctx context.Context, buildContext io.Reader, options client.ImageBuildOptions) (client.ImageBuildResult, error)
	ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error)
	ImageRemove(ctx context.Context, imageID string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error)
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
}

// ReleaseSource is the part of the GitHub client this package uses.
// *github.Client satisfies it.
type ReleaseSource interface {
	LatestRunnerRelease(ctx context.Context, arch string) (github.RunnerRelease, error)
	Download(ctx context.Context, url string) (io.ReadCloser, error)
}

// Mount is a verified runner tree and the mount that exposes it.
type Mount struct {
	Version string
	Spec    mount.Mount
}

// Ref is the image reference of a runner version.
func Ref(version string) string { return Repository + ":" + version }

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Ensure makes sure the newest runner release is available as an image and
// returns the mount for it. arch is the runner's architecture token ("arm64"
// or "x64"). The image already present is reused when it was built from the
// same verified tarball, the same entrypoint and park hook; otherwise the tarball is
// downloaded, its SHA-256 must equal both the release asset's API digest and
// the marker in the release body, and only then is the image built.
func Ensure(ctx context.Context, d Docker, gh ReleaseSource, arch string) (Mount, error) {
	rel, err := gh.LatestRunnerRelease(ctx, arch)
	if err != nil {
		return Mount{}, fmt.Errorf("finding the latest runner release: %w", err)
	}
	ref := Ref(rel.Version)
	result := Mount{
		Version: rel.Version,
		Spec:    mount.Mount{Type: mount.TypeImage, Source: ref, Target: Target, ReadOnly: true},
	}
	ep, park := sha(runner.Entrypoint), sha(runner.Park)

	if rel.DigestSHA256 == rel.BodySHA256 && current(ctx, d, ref, rel.DigestSHA256, ep, park) {
		return result, nil
	}

	tarball, sum, err := fetch(ctx, gh, rel.URL)
	if err != nil {
		return Mount{}, err
	}
	defer func() { _ = os.Remove(tarball) }()
	if err := verify(rel, sum); err != nil {
		return Mount{}, err
	}

	if err := buildImage(ctx, d, ref, tarball, map[string]string{
		labelRunnerSHA:     sum,
		labelEntrypointSHA: ep,
		labelParkSHA:       park,
	}); err != nil {
		return Mount{}, err
	}
	return result, nil
}

// current reports whether ref exists and was built from the verified tarball
// with the current entrypoint and park hook.
func current(ctx context.Context, d Docker, ref, runnerSHA, entrypoint, park string) bool {
	info, err := d.ImageInspect(ctx, ref)
	if err != nil || info.Config == nil {
		return false
	}
	l := info.Config.Labels
	return l[labelRunnerSHA] == runnerSHA && l[labelEntrypointSHA] == entrypoint && l[labelParkSHA] == park
}

// fetch downloads the tarball to a temporary file and returns its path and
// SHA-256. The caller removes the file.
func fetch(ctx context.Context, gh ReleaseSource, url string) (string, string, error) {
	// The release client cuts a download that goes silent; this bounds one that
	// keeps trickling.
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	rc, err := gh.Download(ctx, url)
	if err != nil {
		return "", "", fmt.Errorf("downloading the runner tarball: %w", err)
	}
	defer func() { _ = rc.Close() }()
	f, err := os.CreateTemp("", "local-ci-runner-*.tar.gz")
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), rc)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", "", fmt.Errorf("downloading the runner tarball: %w", err)
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

// verify refuses a tarball that does not match BOTH published hashes and names
// every one it does not match.
func verify(rel github.RunnerRelease, sum string) error {
	var bad []string
	if sum != rel.DigestSHA256 {
		bad = append(bad, fmt.Sprintf("the release API digest (%s)", rel.DigestSHA256))
	}
	if sum != rel.BodySHA256 {
		bad = append(bad, fmt.Sprintf("the release body marker (%s)", rel.BodySHA256))
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("runner %s tarball sha256 %s does not match %s; refusing to build", rel.Version, sum, strings.Join(bad, " and "))
}

func buildImage(ctx context.Context, d Docker, ref, tarball string, labels map[string]string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeContext(pw, f)) }()
	defer func() { _ = pr.Close() }()

	resp, err := d.ImageBuild(ctx, pr, client.ImageBuildOptions{
		Tags:        []string{ref},
		Dockerfile:  dockerfileName,
		Remove:      true,
		ForceRemove: true,
		NetworkMode: "none", // the build only copies files
		Labels:      labels,
	})
	if err != nil {
		return fmt.Errorf("building %s: %w", ref, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := dockerutil.DrainStream(resp.Body); err != nil {
		return fmt.Errorf("building %s: %w", ref, err)
	}
	if _, err := d.ImageInspect(ctx, ref); err != nil {
		return fmt.Errorf("building %s: the image is missing after the build: %w", ref, err)
	}
	return nil
}

// writeContext streams the build context: the runner tree at the root, the
// entrypoint and the park hook, and the Dockerfile (which a .dockerignore keeps out of the image).
func writeContext(w io.Writer, tarball io.Reader) error {
	gz, err := gzip.NewReader(tarball)
	if err != nil {
		return fmt.Errorf("reading the runner tarball: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	tw := tar.NewWriter(w)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the runner tarball: %w", err)
		}
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			return fmt.Errorf("the runner tarball has an unexpected entry %q of type %q", hdr.Name, string(hdr.Typeflag))
		}
		name, err := cleanName(hdr.Name)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		out := *hdr
		out.Name = name
		if hdr.Typeflag == tar.TypeDir {
			out.Name += "/"
		}
		if hdr.Typeflag == tar.TypeLink {
			if out.Linkname, err = cleanName(hdr.Linkname); err != nil {
				return err
			}
		}
		// The format is chosen again for the new header.
		out.Format = tar.FormatUnknown
		if err := tw.WriteHeader(&out); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil {
				return fmt.Errorf("reading the runner tarball: %w", err)
			}
		}
	}
	for _, f := range []struct {
		name string
		mode int64
		body []byte
	}{
		{"entrypoint.sh", 0o755, runner.Entrypoint},
		{"park.sh", 0o755, runner.Park},
		{dockerfileName, 0o644, []byte(dockerfileBody)},
		{".dockerignore", 0o644, []byte(dockerignoreBody)},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(f.body); err != nil {
			return err
		}
	}
	return tw.Close()
}

// cleanName turns a tar entry name into a path inside the context and refuses
// any that would leave it.
func cleanName(name string) (string, error) {
	clean := path.Clean(name)
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("the runner tarball has an entry outside its root: %q", name)
	}
	return clean, nil
}

// Prune removes the local-ci-pool/runner images other than those in keep that
// no container uses. Each keep is a version ("2.338.0") or a full reference: the
// newest version, and any older one a project still runs on because its image
// failed the preflight with the newest. Images of other
// repositories are never touched, except the trees an older pool left under
// local-ci/runner: a tag there that names a version on an image with the
// runner label. A failure on one image does not stop the
// others; the errors are joined.
//
// Rebuilding a version (a new entrypoint, say) moves its tag to the new image
// and leaves the old one untagged but still carrying the pool's labels, so those
// are removed too. An image mount names the tag it was created with, not the
// image, so once the tag has moved no container can be tied to an untagged image
// by name; and Docker removes a mounted image by ID without complaint. The
// untagged ones are therefore removed only when no container mounts any
// runner image at all.
func Prune(ctx context.Context, d Docker, keep ...string) error {
	kept := map[string]bool{}
	for _, k := range keep {
		if !strings.Contains(k, ":") {
			k = Ref(k)
		}
		kept[k] = true
	}
	listed, err := d.ImageList(ctx, client.ImageListOptions{Filters: make(client.Filters).Add("reference", Repository+":*")})
	if err != nil {
		return fmt.Errorf("listing runner images: %w", err)
	}
	images := listed.Items
	old, err := d.ImageList(ctx, client.ImageListOptions{Filters: make(client.Filters).Add("reference", oldRepository+":*")})
	if err != nil {
		return fmt.Errorf("listing runner images: %w", err)
	}
	found, err := d.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return fmt.Errorf("listing containers: %w", err)
	}
	containers := found.Items
	inUse := map[string]bool{}
	for _, c := range containers {
		inUse[c.ImageID] = true
		inUse[c.Image] = true
		for _, m := range c.Mounts {
			if m.Type == mount.TypeImage {
				inUse[m.Source] = true
				inUse[m.Name] = true
			}
		}
	}
	runnerMounted := false
	for _, c := range containers {
		for _, m := range c.Mounts {
			if m.Type == mount.TypeImage && (strings.HasPrefix(m.Name, Repository+":") || strings.HasPrefix(m.Name, oldRepository+":")) {
				runnerMounted = true
			}
		}
	}
	var errs []error
	untagged, err := d.ImageList(ctx, client.ImageListOptions{Filters: make(client.Filters).Add("dangling", "true").Add("label", labelRunnerSHA)})
	if err != nil {
		return fmt.Errorf("listing untagged runner images: %w", err)
	}
	for _, img := range untagged.Items {
		if len(img.RepoTags) > 0 || img.Labels[labelRunnerSHA] == "" || inUse[img.ID] || runnerMounted {
			continue
		}
		if _, err := d.ImageRemove(ctx, img.ID, client.ImageRemoveOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("removing untagged %s: %w", img.ID, err))
		}
	}
	remove := func(img image.Summary, tag string) {
		if inUse[img.ID] || inUse[tag] {
			return
		}
		if _, err := d.ImageRemove(ctx, tag, client.ImageRemoveOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("removing %s: %w", tag, err))
		}
	}
	for _, img := range images {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, Repository+":") && !kept[tag] {
				remove(img, tag)
			}
		}
	}
	for _, img := range old.Items {
		if img.Labels[labelRunnerSHA] == "" {
			continue
		}
		for _, tag := range img.RepoTags {
			if v, ok := strings.CutPrefix(tag, oldRepository+":"); ok && versionTag.MatchString(v) {
				remove(img, tag)
			}
		}
	}
	return errors.Join(errs...)
}

// versionTag is a runner version; a job image's tag is 12 hex and has no dot.
var versionTag = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

var (
	_ Docker        = (*client.Client)(nil)
	_ ReleaseSource = (*github.Client)(nil)
)
