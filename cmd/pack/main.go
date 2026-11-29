package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
)

// host is the binary the image starts: the one layer that differs on every build.
const host = "cloud"

// init is what runs it, as the release does (Dockerfile, ENTRYPOINT).
var entrypoint = []string{"/sbin/tini", "--", "/" + host}

// The user the image runs as: the release's, which the Deployment also states.
const (
	user   = "65532:65532"
	passwd = "root:x:0:0:root:/root:/sbin/nologin\nnobody:x:65534:65534:nobody:/:/sbin/nologin\nnonroot:x:65532:65532:nonroot:/home/nonroot:/sbin/nologin\n"
	group  = "root:x:0:root\nnobody:x:65534:\nnonroot:x:65532:nonroot\n"
)

type options struct {
	base, bin, out  string
	name            string
	version, commit string
	groups          int
}

func main() {
	var o options
	flag.StringVar(&o.base, "base", "", "the runtime image: an OCI archive (hanzo build --target runtime -o)")
	flag.StringVar(&o.bin, "bin", "", "the directory of binaries to lay on it; one of them is "+host)
	flag.StringVar(&o.out, "out", "", "the OCI image layout directory to write")
	flag.StringVar(&o.name, "name", "", "the image's name, without a tag")
	flag.StringVar(&o.version, "version", "", "org.opencontainers.image.version")
	flag.StringVar(&o.commit, "revision", "", "org.opencontainers.image.revision")
	flag.IntVar(&o.groups, "groups", 64, "how many layers the apps are spread over")
	flag.Parse()
	if o.base == "" || o.bin == "" || o.out == "" || o.name == "" || o.groups < 1 || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: pack -base <oci archive> -bin <dir> -out <layout dir> -name <image name> [-version v] [-revision r] [-groups n]")
		os.Exit(2)
	}
	ref, err := pack(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pack:", err)
		os.Exit(1)
	}
	fmt.Println(ref)
}

// pack writes the layout and answers the image's reference.
func pack(o options) (string, error) {
	l, err := open(o.out)
	if err != nil {
		return "", err
	}
	base, err := l.adopt(o.base)
	if err != nil {
		return "", fmt.Errorf("%s: %w", o.base, err)
	}
	names, err := executables(o.bin)
	if err != nil {
		return "", err
	}
	if !slices.Contains(names, host) {
		return "", fmt.Errorf("%s holds no %s: the host is what the image starts", o.bin, host)
	}

	// The layers above the runtime, in the order they stack.
	plan := []spec{{entries: []entry{
		{name: "etc/passwd", mode: 0o644, data: []byte(passwd)},
		{name: "etc/group", mode: 0o644, data: []byte(group)},
	}}}
	spread := make([][]entry, o.groups)
	for _, n := range names {
		if n == host {
			continue
		}
		g := bucket(n, o.groups)
		spread[g] = append(spread[g], entry{name: n, mode: 0o755, path: filepath.Join(o.bin, n)})
	}
	for _, g := range spread {
		if len(g) > 0 {
			plan = append(plan, spec{entries: g})
		}
	}
	plan = append(plan, spec{entries: []entry{{name: host, mode: 0o755, path: filepath.Join(o.bin, host)}}})

	built, err := l.layers(plan)
	if err != nil {
		return "", err
	}

	cfg := config{
		Architecture: base.config.Architecture,
		OS:           base.config.OS,
		Variant:      base.config.Variant,
	}
	cfg.Config.Env = base.config.Config.Env
	cfg.Config.Entrypoint = entrypoint
	cfg.Config.User = user
	cfg.Config.WorkingDir = "/"
	cfg.Config.ExposedPorts = map[string]struct{}{"8080/tcp": {}, "9090/tcp": {}, "9653/tcp": {}}
	cfg.Config.Labels = map[string]string{
		"org.opencontainers.image.source":   "https://github.com/hanzoai/cloud",
		"org.opencontainers.image.revision": o.commit,
		"org.opencontainers.image.version":  o.version,
		"ai.hanzo.image.built":              "local",
	}
	cfg.RootFS.Type = "layers"
	cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, base.config.RootFS.DiffIDs...)
	layers := append([]descriptor(nil), base.manifest.Layers...)
	for _, b := range built {
		cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, b.diffID)
		layers = append(layers, b.descriptor)
	}

	cd, err := l.putJSON(cfg, mediaConfig)
	if err != nil {
		return "", err
	}
	md, err := l.putJSON(manifest{SchemaVersion: 2, MediaType: mediaManifest, Config: cd, Layers: layers}, mediaManifest)
	if err != nil {
		return "", err
	}
	tag := md.Digest[len("sha256:"):][:16]
	ref := o.name + ":" + tag
	md.Annotations = map[string]string{
		"io.containerd.image.name":          ref,
		"org.opencontainers.image.ref.name": tag,
	}
	md.Platform = &platform{Architecture: cfg.Architecture, OS: cfg.OS, Variant: cfg.Variant}
	if err := l.finish(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []descriptor{md}}, append(layers, cd, md)); err != nil {
		return "", err
	}
	return ref, nil
}

// executables are the regular files in dir a process could start, by name.
func executables(dir string) ([]string, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, de := range des {
		fi, err := de.Info()
		if err != nil {
			return nil, err
		}
		exec := fi.Mode()&0o111 != 0 || (runtime.GOOS == "windows" && filepath.Ext(de.Name()) == "" && !strings.HasPrefix(de.Name(), "."))
		if fi.Mode().IsRegular() && exec {
			out = append(out, de.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// bucket is the layer an app is in: a property of its name alone, so adding an app
// moves no other one.
func bucket(name string, n int) int {
	h := fnv.New32a()
	h.Write([]byte(name))
	return int(h.Sum32() % uint32(n))
}

// layers builds every planned layer, several at a time, and answers them in order.
func (l *layout) layers(plan []spec) ([]layer, error) {
	out := make([]layer, len(plan))
	errs := make([]error, len(plan))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i := range plan {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], errs[i] = l.layer(plan[i])
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, l.remember()
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
