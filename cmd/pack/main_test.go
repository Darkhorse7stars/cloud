package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

const mediaLayerGzip = "application/vnd.oci.image.layer.v1.tar+gzip"

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// runtime writes an OCI archive the way a builder does: one image of one layer,
// behind an index that also names an attestation.
func runtimeArchive(t *testing.T, dir string) string {
	t.Helper()
	var lt bytes.Buffer
	tw := tar.NewWriter(&lt)
	body := []byte("#!tini\n")
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "sbin/tini", Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	tw.Write(body)
	tw.Close()
	var lz bytes.Buffer
	gz := gzip.NewWriter(&lz)
	gz.Write(lt.Bytes())
	gz.Close()

	var cfg config
	cfg.Architecture, cfg.OS = "arm64", "linux"
	cfg.Config.Env = []string{"PATH=/usr/bin:/bin"}
	cfg.RootFS.Type, cfg.RootFS.DiffIDs = "layers", []string{sum(lt.Bytes())}
	cb := mustJSON(cfg)
	mb := mustJSON(manifest{SchemaVersion: 2, MediaType: mediaManifest,
		Config: descriptor{MediaType: mediaConfig, Digest: sum(cb), Size: int64(len(cb))},
		Layers: []descriptor{{MediaType: mediaLayerGzip, Digest: sum(lz.Bytes()), Size: int64(lz.Len())}}})
	att := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{},"layers":[]}`)
	ib := mustJSON(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []descriptor{
		{MediaType: mediaManifest, Digest: sum(mb), Size: int64(len(mb)), Platform: &platform{Architecture: "arm64", OS: "linux"}},
		{MediaType: mediaManifest, Digest: sum(att), Size: int64(len(att)), Platform: &platform{Architecture: "unknown", OS: "unknown"}},
	}})
	top := mustJSON(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []descriptor{{MediaType: mediaIndex, Digest: sum(ib), Size: int64(len(ib))}}})

	path := filepath.Join(dir, "runtime.oci.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := tar.NewWriter(f)
	add := func(name string, b []byte) {
		if err := out.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(b))}); err != nil {
			t.Fatal(err)
		}
		out.Write(b)
	}
	add("blobs/sha256/"+sum(lz.Bytes())[7:], lz.Bytes())
	add("blobs/sha256/"+sum(cb)[7:], cb)
	add("blobs/sha256/"+sum(mb)[7:], mb)
	add("blobs/sha256/"+sum(att)[7:], att)
	add("blobs/sha256/"+sum(ib)[7:], ib)
	add("index.json", top)
	add("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func binaries(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		mode := os.FileMode(0o755)
		if strings.HasSuffix(name, ".txt") {
			mode = 0o644
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// read answers the layout's one image: its reference, manifest and configuration.
func read(t *testing.T, out string) (string, manifest, config) {
	t.Helper()
	var idx index
	load(t, filepath.Join(out, "index.json"), &idx)
	if len(idx.Manifests) != 1 {
		t.Fatalf("the layout names %d images", len(idx.Manifests))
	}
	var m manifest
	load(t, blobPath(out, idx.Manifests[0].Digest), &m)
	var c config
	load(t, blobPath(out, m.Config.Digest), &c)
	return idx.Manifests[0].Annotations["io.containerd.image.name"], m, c
}

func blobPath(out, digest string) string {
	return filepath.Join(out, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

func load(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// files answers what a layer holds, and checks the layer against both of its names:
// the digest of its bytes and the diff id of its contents.
func files(t *testing.T, out string, d descriptor, diffID string) map[string]*tar.Header {
	t.Helper()
	b, err := os.ReadFile(blobPath(out, d.Digest))
	if err != nil {
		t.Fatal(err)
	}
	if sum(b) != d.Digest || int64(len(b)) != d.Size {
		t.Fatalf("the layer %s is %d bytes hashing to %s", d.Digest, len(b), sum(b))
	}
	var plain []byte
	switch d.MediaType {
	case mediaLayer:
		zr, err := zstd.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		plain, err = io.ReadAll(zr)
		zr.Close()
		if err != nil {
			t.Fatal(err)
		}
	case mediaLayerGzip:
		gz, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		plain, err = io.ReadAll(gz)
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unexpected layer mediaType %q", d.MediaType)
	}
	if sum(plain) != diffID {
		t.Fatalf("the layer %s unpacks to %s, and the configuration says %s", d.Digest, sum(plain), diffID)
	}
	got := map[string]*tar.Header{}
	tr := tar.NewReader(bytes.NewReader(plain))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = h
	}
}

func TestTheImageIsTheRuntimeAndTheBinaries(t *testing.T) {
	dir := t.TempDir()
	o := options{
		base: runtimeArchive(t, dir), out: filepath.Join(dir, "image"), name: "hanzo.local/hanzoai/cloud",
		bin:     binaries(t, dir, map[string]string{"cloud": "host", "iam": "iam app", "crm": "crm app", "notes.txt": "not a binary"}),
		version: "v1-local", commit: "abc", groups: 4,
	}
	ref, err := pack(o)
	if err != nil {
		t.Fatal(err)
	}
	named, m, c := read(t, o.out)
	if ref != named || !strings.HasPrefix(ref, o.name+":") || len(ref) != len(o.name)+17 {
		t.Fatalf("pack answered %q and the layout names %q", ref, named)
	}
	if c.Architecture != "arm64" || c.OS != "linux" {
		t.Fatalf("the image is for %s/%s, not the runtime's linux/arm64", c.OS, c.Architecture)
	}
	if strings.Join(c.Config.Entrypoint, " ") != "/sbin/tini -- /cloud" || c.Config.User != "65532:65532" {
		t.Fatalf("the image starts %v as %q", c.Config.Entrypoint, c.Config.User)
	}
	if len(c.Config.Env) != 1 || c.Config.Env[0] != "PATH=/usr/bin:/bin" {
		t.Fatalf("the runtime's environment was not kept: %v", c.Config.Env)
	}
	if c.Config.Labels["org.opencontainers.image.revision"] != "abc" || c.Config.Labels["org.opencontainers.image.version"] != "v1-local" {
		t.Fatalf("the image does not say what it was built from: %v", c.Config.Labels)
	}
	if len(m.Layers) != len(c.RootFS.DiffIDs) {
		t.Fatalf("%d layers, %d diff ids", len(m.Layers), len(c.RootFS.DiffIDs))
	}

	all := map[string]*tar.Header{}
	for i, d := range m.Layers {
		for name, h := range files(t, o.out, d, c.RootFS.DiffIDs[i]) {
			all[name] = h
		}
	}
	for _, name := range []string{"sbin/tini", "etc/passwd", "etc/group", "cloud", "iam", "crm"} {
		if all[name] == nil {
			t.Errorf("the image holds no /%s", name)
		}
	}
	if all["notes.txt"] != nil {
		t.Error("a file that is not executable was shipped")
	}
	// The host is the top layer, alone: it is the one that changes on every build.
	top := files(t, o.out, m.Layers[len(m.Layers)-1], c.RootFS.DiffIDs[len(m.Layers)-1])
	if len(top) != 1 || top["cloud"] == nil {
		t.Fatalf("the top layer holds %d files, want the host alone", len(top))
	}
	if h := all["iam"]; h.Mode != 0o755 || h.Uid != 0 || h.Gid != 0 || !h.ModTime.Equal(time.Unix(0, 0)) {
		t.Errorf("/iam is %o, owner %d:%d, dated %s", h.Mode, h.Uid, h.Gid, h.ModTime)
	}
}

// What makes a second build fast, and a second load small: a layer is its files and
// nothing else, so the same files are the same layer, and one changed app changes
// its layer and the image's name and leaves every other layer alone.
func TestALayerIsItsFiles(t *testing.T) {
	dir := t.TempDir()
	o := options{
		base: runtimeArchive(t, dir), out: filepath.Join(dir, "image"), name: "hanzo.local/x",
		bin:    binaries(t, dir, map[string]string{"cloud": "host", "iam": "iam app", "crm": "crm app", "kms": "kms app"}),
		groups: 64,
	}
	first, err := pack(o)
	if err != nil {
		t.Fatal(err)
	}
	_, m1, _ := read(t, o.out)

	// Again, from nothing, in another directory: the same image, byte for byte.
	again := o
	again.out = filepath.Join(dir, "again")
	second, err := pack(again)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("the same files made %s and then %s", first, second)
	}

	// One app changes.
	if err := os.WriteFile(filepath.Join(o.bin, "crm"), []byte("crm app, edited"), 0o755); err != nil {
		t.Fatal(err)
	}
	third, err := pack(o)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("an edited app left the image's name as it was")
	}
	_, m3, _ := read(t, o.out)
	if len(m1.Layers) != len(m3.Layers) {
		t.Fatalf("%d layers became %d", len(m1.Layers), len(m3.Layers))
	}
	changed := 0
	for i := range m1.Layers {
		if m1.Layers[i].Digest != m3.Layers[i].Digest {
			changed++
		}
	}
	if changed != 1 {
		t.Fatalf("one edited app changed %d layers", changed)
	}

	// The layout is the image and no more: the layer the edit replaced is gone.
	des, err := os.ReadDir(filepath.Join(o.out, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	if want := len(m3.Layers) + 2; len(des) != want {
		t.Fatalf("the layout holds %d blobs for an image of %d", len(des), want)
	}
}

func TestWhatIsRefused(t *testing.T) {
	dir := t.TempDir()
	base := runtimeArchive(t, dir)
	if _, err := pack(options{base: base, out: filepath.Join(dir, "a"), name: "x", groups: 4,
		bin: binaries(t, t.TempDir(), map[string]string{"iam": "an app and no host"})}); err == nil || !strings.Contains(err.Error(), "no cloud") {
		t.Errorf("a directory with no host: %v", err)
	}
	if _, err := pack(options{base: filepath.Join(dir, "absent.tar"), out: filepath.Join(dir, "b"), name: "x", groups: 4,
		bin: binaries(t, t.TempDir(), map[string]string{"cloud": "host"})}); err == nil {
		t.Error("a runtime archive that does not exist was packed")
	}
}
