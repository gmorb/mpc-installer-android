package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Job is one install run; the page polls it for log lines.
type Job struct {
	mu     sync.Mutex
	ID     string
	State  string // running, done, failed
	Lines  []string
	Result string
	Notes  []string // what the user still has to do, shown with the result
	OK     []string // packages that installed: "catalog:<id>" or "upload:<handle>" (the page unticks them, uploads are dropped)
}

// ok records that a package installed.
func (j *Job) ok(p *Package) {
	j.mu.Lock()
	j.OK = append(j.OK, p.Key)
	j.mu.Unlock()
}

func (j *Job) okList() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string{}, j.OK...)
}

func (j *Job) log(format string, a ...any) {
	j.mu.Lock()
	j.Lines = append(j.Lines, fmt.Sprintf(format, a...))
	j.mu.Unlock()
}

// note logs a line that also goes with the result on the page, for what the user still has to do.
func (j *Job) note(format string, a ...any) {
	j.log("NOTE: "+format, a...)
	j.mu.Lock()
	j.Notes = append(j.Notes, fmt.Sprintf(format, a...))
	j.mu.Unlock()
}

func (j *Job) noteList() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string{}, j.Notes...)
}

func (j *Job) finish(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil {
		j.State, j.Result = "failed", err.Error()
	} else {
		j.State, j.Result = "done", "Done."
	}
}

// snapshot returns the state and the lines after `since`.
func (j *Job) snapshot(since int) (state string, lines []string, next int, result string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if since < 0 || since > len(j.Lines) {
		since = 0
	}
	return j.State, append([]string{}, j.Lines[since:]...), len(j.Lines), j.Result // [] not null in JSON, also with no lines
}

type Item struct {
	Catalog *CatPlugin // to download first, or nil for a package the user dropped in
	Pkg     *Package   // set for dropped zips; filled in after the download for catalog ones
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// RunInstall downloads and checks what has to be downloaded, copies every package to the device, then installs them with MPC
// stopped once and started once (packages whose installer predates -n run first, each with its own restart).
// InstallOpts are the page's choices beyond what to install and where.
type InstallOpts struct {
	// Register runs the app's own sync.sh after the install, while MPC is stopped for it: every plugin folder in
	// every location gets into MPC's plugin list, nothing on the device needed. Like vstscanner.sh, but it only adds and fixes
	// entries (and backs up MPC.settings) instead of rebuilding the list.
	Register bool
	// Restart restarts MPC after a VST2 Plugins install (RunNativeInstall), so it lists the new plugins straight away.
	Restart bool
	// OnOK is told about each package as soon as it is installed (the server drops an uploaded zip then).
	OnOK func(*Package)
}

func (o InstallOpts) done(j *Job, p *Package) {
	j.ok(p)
	if o.OnOK != nil {
		o.OnOK(p)
	}
}

func RunInstall(dev *Device, root Root, items []Item, workDir string, j *Job, refresh func(), opts ...InstallOpts) (err error) {
	var o InstallOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	defer func() {
		if refresh != nil {
			refresh() // re-read what is on the device before the page is told it is done, also when only some went in
		}
		j.finish(err)
	}()
	if p := dev.Info.problems(); len(p) > 0 {
		return errors.New("this device cannot be installed to: " + strings.Join(p, "; "))
	}
	var pkgs []*Package
	defer func() { dropDownloads(pkgs) }()
	for _, it := range items {
		if it.Catalog != nil {
			c, err := it.Catalog.For(dev.Info)
			if err != nil {
				return err
			}
			dest := filepath.Join(workDir, c.ID+"-"+c.Version+".zip")
			j.log("Downloading %s %s (%d KB)", c.Name, c.Version, c.Size/1024)
			next := int64(0)
			if err := Download(c, dest, func(done, total int64) {
				if total > 0 && done*4/total >= next && done*4/total > 0 {
					j.log("  %d%%", done*100/total)
					next = done*4/total + 1
				}
			}); err != nil {
				return err
			}
			p, err := OpenPackage(dest, "catalog")
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
			p.Key = "catalog:" + c.ID
			j.log("%s %s downloaded and checked against the catalog's sha256.", c.Name, c.Version)
			pkgs = append(pkgs, p)
		} else {
			it.Pkg.Key = "upload:" + it.Pkg.Handle
			pkgs = append(pkgs, it.Pkg)
		}
	}
	if len(pkgs) == 0 {
		return errors.New("nothing selected")
	}
	for _, p := range pkgs {
		if p.Native {
			return fmt.Errorf("%s is made for MPC OS 3.10.1's %s folder (inMusic's SDK format): choose \"%s folder\" as the install method", p.Title, VST2Dir, VST2Dir)
		}
	}
	for _, p := range pkgs { // a zip dropped in by hand may be for the other generation
		for _, m := range p.Plugins {
			if !archFits(m.Arch, dev.Info.Arch) {
				return fmt.Errorf("%s is built for %s, but this device is %s (%s): get the %s zip", p.Title, m.Arch, dev.Info.Arch, genName(dev.Info.Arch), otherZip(dev.Info.Arch))
			}
		}
	}
	if root.NoExec { // a note, not a refusal: the same drive is mounted with and without noexec at different times
		j.log("Note: %s (%s) is mounted noexec right now. If the plugins only show \"Load Plugin\" in MPC, restart the MPC with the drive in, then register the plugin folders (the box \"Something missing from the plugin list?\").", root.Label, root.Path)
	}
	var need int64
	for _, p := range pkgs {
		if p.Addin { // goes to the addins folder on /data, not to the chosen plugin location
			continue
		}
		need += p.Unpacked
		if root.NoSymlinks && p.Symlinks > 0 {
			return fmt.Errorf("%s contains %d symbolic links (for example a bundled Python), but %s is formatted %s, which cannot store them: install it on the internal drive instead", p.Title, p.Symlinks, root.Label, strings.ToUpper(root.FS))
		}
	}
	if needKB := (need*11/10 + 1023) / 1024; root.FreeKB > 0 && needKB > root.FreeKB { // with a tenth to spare, rounded up
		return fmt.Errorf("%s has %d MB free, these plugins need about %d MB", root.Label, root.FreeKB/1024, (needKB+1023)/1024)
	}
	plugins := false
	for _, p := range pkgs {
		if p.Addin {
			j.log("%s is an addin: it goes to %s/%s", p.Title, dev.cfg.AddinsDir, p.Plugins[0].ID)
		} else {
			plugins = true
		}
	}
	if plugins {
		j.log("Installing to %s (%s)", root.Label, root.Path)
		if !root.InContent && root.Path != "" {
			j.log("Note: MPC does not list %s as a content location, so a plugin's screen may not show until you add it in MPC's settings", root.Path)
		}
	}
	if dev.Info.TmpFreeKB > 0 && need/1024*13/10 > dev.Info.TmpFreeKB {
		return fmt.Errorf("the device's /tmp has %d MB free, these packages need about %d MB to unpack", dev.Info.TmpFreeKB/1024, need*13/10/(1<<20))
	}
	tmp := dev.cfg.RemoteTmp + "/mpc-installer-" + randHex(4)
	cleanup := func() { dev.Run("rm -rf "+shQuote(tmp), nil, nil) }
	for i, p := range pkgs {
		j.log("Copying %s to the device (%d MB unpacked)", p.Title, p.Unpacked>>20)
		dir := fmt.Sprintf("%s/p%d", tmp, i+1)
		var out []string
		copyOnce := func(cmd string) (int, error) { // each attempt streams the package through a pipe of its own
			pr, pw := io.Pipe()
			go func() { pw.CloseWithError(p.WriteTar(pw)) }()
			out = nil
			code, err := dev.Run(cmd, pr, func(l string) { out = append(out, l) })
			pr.Close()
			return code, err
		}
		code, rerr := copyOnce("mkdir -p " + shQuote(dir) + " && tar -xf - -C " + shQuote(dir))
		if connectionLost(rerr) && dev.host != "" { // nothing is installed and MPC is untouched yet, so copying again is safe
			j.log("The connection to the device dropped while copying %s (%v). Reconnecting and copying it again.", p.Title, rerr)
			if cerr := dev.reconnect(); cerr != nil {
				return fmt.Errorf("the connection to the device dropped while copying %s and could not be made again (%v). Nothing was installed and MPC was not stopped. Keep this app in front during an install, check the Wi-Fi (and any VPN), then try again", p.Title, cerr)
			}
			code, rerr = copyOnce("rm -rf " + shQuote(dir) + " && mkdir -p " + shQuote(dir) + " && tar -xf - -C " + shQuote(dir))
		}
		if connectionLost(rerr) {
			cleanup()
			return fmt.Errorf("the connection to the device dropped while copying %s (%v). Nothing was installed and MPC was not stopped. Keep this app in front during an install, check the Wi-Fi (and any VPN), then try again", p.Title, rerr)
		}
		if rerr != nil || code != 0 {
			cleanup()
			return fmt.Errorf("copying %s failed (status %d): %v %s", p.Title, code, rerr, strings.Join(out, " "))
		}
	}
	syncRoots := ""
	if o.Register {
		for name, data := range map[string][]byte{"sync.sh": syncSH, "plugin_list.awk": pluginListAWK} {
			code, rerr := dev.Run("mkdir -p "+shQuote(tmp+"/sync")+" && cat > "+shQuote(tmp+"/sync/"+name), bytes.NewReader(data), nil)
			if rerr != nil || code != 0 {
				cleanup()
				return fmt.Errorf("cannot copy the plugin-list script to the device (status %d): %v", code, rerr)
			}
		}
		syncRoots = dev.syncRoots()
		j.log("After installing, every plugin folder on the device is registered with MPC (the app's own script; MPC.settings is backed up first)")
	}
	script := installScriptWith(root.Path, dev.cfg.AddinsDir, tmp, pkgs, dev.Info.Settings, syncRoots)
	j.log("Installing (MPC is stopped once and started again at the end)")
	code, rerr := dev.RunToEnd(script, func(l string) {
		if n, ok := strings.CutPrefix(l, "@@ok "); ok { // the script says a package is in place
			if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && i >= 1 && i <= len(pkgs) {
				o.done(j, pkgs[i-1])
			}
			return
		}
		j.log("  %s", l)
	}, j.log)
	if rerr != nil {
		cleanup()
		return rerr
	}
	if code != 0 {
		return fmt.Errorf("the installer stopped with status %d (see the log). MPC was started again; nothing after the failing plugin was installed", code)
	}
	return nil
}

// installScript is the one shell script that runs on the device. Packages with an old installer go first (each restarts MPC
// itself); the rest run between one stop and one start. MPC is started again even when something fails. An addin installs to
// <addins>/<id> and records its version in its own folder (addin.manifest), not in .mpc-store.
func installScript(synths, addins, tmp string, pkgs []*Package) string {
	return installScriptWith(synths, addins, tmp, pkgs, "", "")
}

// installScriptWith is installScript plus registering every plugin folder (InstallOpts.Register) once everything is in place,
// while MPC is stopped for the batch, so MPC restarts once.
// syncRoots, when not empty, runs sync.sh from $T/sync with those -t options while MPC is stopped (InstallOpts.Register).
func installScriptWith(synths, addins, tmp string, pkgs []*Package, settings, syncRoots string) string {
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	w("T=%s; SYN=%s; STATE=\"$SYN/.mpc-store\"; rc=0", shQuote(tmp), shQuote(synths))
	w("%s", svcLine)
	// A zip built before its installer picked the service itself runs `systemctl stop acvs` and fails where there is no acvs. Put a
	// systemctl in front of it that says the real unit where the installer says acvs (the plain name only, other arguments pass through).
	w(`if [ "$SVC" != acvs ]; then mkdir -p "$T/bin"; REAL=$(command -v systemctl); printf '%%s\n' '#!/bin/sh' 'n=$#; while [ $n -gt 0 ]; do a=$1; shift; [ "$a" = acvs ] && a="'"$SVC"'"; set -- "$@" "$a"; n=$((n-1)); done' 'exec '"$REAL"' "$@"' > "$T/bin/systemctl"; chmod 755 "$T/bin/systemctl"; PATH="$T/bin:$PATH"; export PATH; fi`)
	target := func(p *Package) string { // what install.sh gets as -t
		if p.Addin {
			return shQuote(addins + "/" + p.Plugins[0].ID)
		}
		return `"$SYN"`
	}
	record := func(p *Package) {
		for i := range pkgs {
			if pkgs[i] == p {
				w("  echo '@@ok %d'", i+1) // read by RunInstall, not shown
			}
		}
		if p.Addin {
			return
		}
		for _, m := range p.Plugins {
			if m.ID == "" {
				continue
			}
			w(`  mkdir -p "$SYN"; touch "$STATE"; awk -F'\t' -v id=%s '$1 != id' "$STATE" > "$STATE.new"; printf '%%s\t%%s\t%%s\t%%s\n' %s %s %s %s >> "$STATE.new"; mv "$STATE.new" "$STATE"`,
				shQuote(m.ID), shQuote(m.ID), shQuote(m.Version), shQuote(m.Skin), shQuote(strconv.Itoa(m.ParamCompat)))
		}
	}
	for i, p := range pkgs {
		if p.Defer {
			continue
		}
		w("if [ $rc = 0 ]; then")
		w("%s", settleMPC)
		w("  printf '%%s\\n' %s", shQuote("Installing "+p.Title+" (its installer restarts MPC by itself)"))
		w(`  if sh "$T/p%d/install.sh" -y -t %s; then`, i+1, target(p))
		record(p)
		w("  else rc=1; fi")
		w("fi")
	}
	anyDefer := false
	for _, p := range pkgs {
		anyDefer = anyDefer || p.Defer
	}
	register := func() {
		if syncRoots == "" {
			return
		}
		w("if [ $rc = 0 ]; then")
		w("  echo 'Registering every plugin folder with MPC'")
		w(`  (cd "$T/sync" && MPC_SETTINGS=%s sh sync.sh -y -n%s) || { echo 'registering failed (see above): MPC.settings is unchanged unless it said Done'; rc=5; }`, shQuote(settings), syncRoots)
		w("fi")
	}
	if anyDefer || syncRoots != "" { // MPC is stopped once for the batch and for registering
		w("if [ $rc = 0 ]; then")
		w("%s", settleMPC)
		w("  systemctl stop $SVC")
		w("  i=0; while %s && [ $i -lt 30 ]; do sleep 1; i=$((i + 1)); done", mpcRuns)
		w(`  if ` + mpcRuns + `; then echo "MPC did not stop: nothing was installed"; rc=3; fi`)
		w("fi")
		for i, p := range pkgs {
			if !p.Defer {
				continue
			}
			w("if [ $rc = 0 ]; then")
			w("  printf '%%s\\n' %s", shQuote("Installing "+p.Title))
			w(`  if sh "$T/p%d/install.sh" -y -n -t %s; then`, i+1, target(p))
			record(p)
			w("  else rc=1; fi")
			w("fi")
		}
		register()
		w("%s", emptyImageCache)
		w("systemctl start $SVC")
	}
	w(`rm -rf "$T"`)
	w("exit $rc")
	return b.String()
}

// tempWorkDir makes a private folder for downloads and uploaded zips.
func tempWorkDir() (string, error) { return os.MkdirTemp("", "mpc-installer-") }
