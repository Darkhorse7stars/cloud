package host

import (
	"context"

	"hanzo.ai/cloud/internal/confine"
	"hanzo.ai/cloud/manifest"
	"zap-proto.io/zip"
)

// confined is what zip starts for app a: the plugin run by the launcher, which puts
// the network block on the process and becomes the plugin. An app on
// manifest.Network keeps its own connections and is started as it is; there is no
// other way to start a plugin without the block. A plugin that is already running
// elsewhere (an address) is not ours to start and is left alone.
//
// The launcher is not looked for here. If it is not beside the host the plugin
// fails to start and the error names the path.
func confined(a manifest.App, p zip.Plugin) zip.Plugin {
	if p.Addr != "" || manifest.Direct(a.Name) || manifest.DirectSQLRequired() || confine.Platform() == confine.None {
		return p
	}
	src, sum := p.Path, ""
	if p.URL != "" {
		src, sum = p.URL, p.Sum
	}
	if src == "" || len(p.Bin) > 0 {
		return p // nothing to hand the launcher; zip reports what is missing
	}
	if sum == "" {
		sum = "-"
	}
	q := p
	q.Path, q.URL, q.Sum, q.Bin = confine.Launcher(), "", "", nil
	q.Args = confine.Command(a.Name, p.Dir, src, sum, p.Args)
	return q
}

// startConfine serves the launchers' refusal reports in the runtime directory:
// which app was refused what is named in the log and counted. Where the platform
// reports nothing (macOS), it does nothing.
func startConfine(ctx context.Context, app *zip.App, dir string, log interface{ Warn(string, ...any) }) error {
	known := map[string]bool{}
	for _, n := range manifest.Names() {
		known[n] = true
	}
	who := func(pid int, claimed string) (string, bool) {
		for _, s := range app.Plugins() {
			if s.PID == pid {
				return s.Name, true
			}
		}
		return claimed, known[claimed]
	}
	return confine.Listen(ctx, dir, who, confine.Count(log))
}
