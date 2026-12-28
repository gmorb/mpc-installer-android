package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// RunNativeInstall puts plugins into the VST2 Plugins folder of a drive, for MPC OS 3.10.1 and later (native.go). Each package is
// downloaded (catalog) or taken as dropped in, converted on the fly when it is in the catalog's older format, and copied plugin
// folder by plugin folder: unpacked into a staging folder on the same drive, moved into place (an older copy is replaced), and
// its file sizes checked. MPC keeps running; with opts.Restart it is restarted at the end so it lists them straight away.
// A plugin that fails does not stop the others: the job fails at the end, naming the ones that did not install.
func RunNativeInstall(dev *Device, drive VDrive, items []Item, workDir string, j *Job, refresh func(), opts ...InstallOpts) (err error) {
	var o InstallOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	defer func() {
		if refresh != nil {
			refresh()
		}
		j.finish(err)
	}()
	if p := dev.Info.nativeProblems(); len(p) > 0 {
		return errors.New("this device cannot be installed to: " + strings.Join(p, "; "))
	}
	if !drive.HasFolder {
		return fmt.Errorf("%s has no %s folder yet: create it first", drive.Label, VST2Dir)
	}
	var pkgs []*Package
	var failed []string // names of the ones that did not install; the others go ahead
	skip := func(title string, err error) {
		j.log("%s was skipped: %v", title, err)
		failed = append(failed, title)
	}
	fetch := func(it Item) (*Package, error) {
		c, err := it.Catalog.For(dev.Info)
		if err != nil {
			return nil, err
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
			return nil, err
		}
		p, err := OpenPackage(dest, "catalog")
		if err != nil {
			os.Remove(dest)
			return nil, err
		}
		p.Key = "catalog:" + c.ID
		j.log("%s %s downloaded and checked against the catalog's sha256.", c.Name, c.Version)
		return p, nil
	}
	if len(items) == 0 {
		return errors.New("nothing selected")
	}
	defer func() { dropDownloads(pkgs) }()
	for _, it := range items {
		if it.Catalog == nil {
			it.Pkg.Key = "upload:" + it.Pkg.Handle
			pkgs = append(pkgs, it.Pkg)
			continue
		}
		p, err := fetch(it)
		if err != nil {
			skip(it.Catalog.Name, err)
			continue
		}
		pkgs = append(pkgs, p)
	}

	// convert everything first, so a package that cannot go in is found before anything is copied
	type planned struct {
		p       *Package
		folders []NFolder
	}
	var plan []planned
	var need int64
	for _, p := range pkgs {
		fs, err := p.NativeFolders(dev.Info.Arch)
		for i := 0; i < len(fs) && err == nil; i++ {
			if fs[i].Links > 0 && noSymlinkFS(drive.FS) {
				err = fmt.Errorf("it contains %d symbolic links, but %s is formatted %s, which cannot store them: use a drive formatted ext4", fs[i].Links, drive.Label, strings.ToUpper(drive.FS))
			} else {
				err = fs[i].placePresets(drive.Folder())
			}
		}
		if err != nil {
			skip(p.Title, err)
			continue
		}
		for _, f := range fs {
			need += f.Unpacked
			if !p.Native {
				j.log("Converted %s %s for MPC OS 3.10.1: %s/%s", f.Title, f.Version, VST2Dir, f.Name)
			}
			for _, n := range f.Notes {
				j.log("  Note: %s", n)
			}
		}
		plan = append(plan, planned{p, fs})
	}
	total := len(failed)
	for _, pl := range plan {
		total += len(pl.folders)
	}
	if len(plan) == 0 {
		return fmt.Errorf("nothing was installed (%s): see the log for why", strings.Join(failed, ", "))
	}
	if needKB := (need*11/10 + 1023) / 1024; drive.FreeKB > 0 && needKB > drive.FreeKB {
		return fmt.Errorf("%s has %d MB free, these plugins need about %d MB", drive.Label, drive.FreeKB/1024, (needKB+1023)/1024)
	}
	if drive.NoExec {
		j.log("Note: %s is mounted noexec right now. If a plugin does not load in MPC, restart the MPC with the drive in.", drive.Label)
	}
	j.log("Installing to %s (%s)", drive.Label, drive.Folder())

	for _, pl := range plan {
		okAll := true
		for _, f := range pl.folders {
			if err := copyNativeFolder(dev, drive, f, j); err != nil {
				j.log("%s did not install: %v", f.Title, err)
				failed = append(failed, f.Title)
				okAll = false
				continue
			}
			j.log("%s is in place (%d files checked).", f.Title, len(f.sizes()))
			warnROMs(dev, drive, f, j)
		}
		if okAll {
			o.done(j, pl.p)
		}
	}
	if len(failed) < total {
		dev.warnSwitch(j)
	}
	if o.Restart && len(failed) < total {
		RestartMPC(dev, j)
	}
	j.log("On the MPC, the plugins are under External Plugins in the plugin browser. Preferences > Enhancements (Beta) > Enable Enhancements and External Plugin Support must be on.")
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d plugins did not install (%s): see the log. They stay ticked so you can try again", len(failed), total, strings.Join(failed, ", "))
	}
	return nil
}

var wcRe = regexp.MustCompile(`^\s*(\d+)\s+\./(.*)$`)

// copyNativeFolder streams one plugin folder into <drive>/.mpc-installer-stage, moves it into VST2 Plugins (an older copy is set
// aside, and put back if the new one does not check out) and compares every file's size. A dropped connection during the copy
// is retried once after reconnecting: nothing in VST2 Plugins has changed at that point.
func copyNativeFolder(dev *Device, drive VDrive, f NFolder, j *Job) error {
	if f.Name == "" || f.Name == "." || f.Name == ".." || strings.ContainsAny(f.Name, "/\\\x00\n") {
		return fmt.Errorf("unsafe plugin folder name %q", f.Name)
	}
	vst, stage := drive.Folder(), strings.TrimRight(drive.Path, "/")+"/.mpc-installer-stage"
	q := shQuote
	unpack := "set -e; T=" + q(stage) + "; rm -rf \"$T\"; mkdir -p \"$T\"; tar -xof - -C \"$T\"; [ -f \"$T\"/" + q(f.Name) + "/plugin.json ]"
	var out []string
	copyOnce := func() (int, error) {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(f.WriteTar(pw)) }()
		out = nil
		code, err := dev.Run(unpack, pr, func(l string) { out = append(out, l) })
		pr.Close()
		return code, err
	}
	j.log("Copying %s (%d KB)", f.Name, (f.Unpacked+1023)/1024)
	code, err := copyOnce()
	if connectionLost(err) && dev.host != "" {
		j.log("The connection dropped while copying %s (%v). Reconnecting and copying it again.", f.Title, err)
		if cerr := dev.reconnect(); cerr != nil {
			return fmt.Errorf("the connection dropped and could not be made again (%v); keep this app in front during an install and check the Wi-Fi", cerr)
		}
		code, err = copyOnce()
	}
	if err != nil || code != 0 {
		dev.Run("rm -rf "+q(stage), nil, nil)
		if err != nil {
			return fmt.Errorf("copy failed: %v", err)
		}
		return fmt.Errorf("copy failed (status %d) %s", code, strings.Join(out, " "))
	}
	move := "set -e; V=" + q(vst) + "; T=" + q(stage) + "; N=" + q(f.Name) + "\n"
	if f.WasNamed != "" && f.WasNamed != f.Name && f.Bin != "" {
		// an earlier version of the app put this plugin in a folder with the wrong name: that copy is the one to update
		move += "W=" + q(f.WasNamed) + "; if [ -f \"$V/$W/\"" + q(f.Bin) + " ]; then if [ -e \"$V/$N\" ]; then echo @@double; else mv \"$V/$W\" \"$V/$N\"; echo @@renamed; fi; fi\n"
	}
	move += "rm -rf \"$T/.old\"; if [ -e \"$V/$N\" ]; then mv \"$V/$N\" \"$T/.old\"; fi\n" +
		"mv \"$T/$N\" \"$V/$N\"\n" +
		"cd \"$V/$N\" && find . -type f -exec wc -c {} \\;"
	got := map[string]int64{}
	out = nil
	code, err = dev.Run(move, nil, func(l string) {
		if m := wcRe.FindStringSubmatch(l); m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			got[m[2]] = n
		} else if strings.TrimSpace(l) == "@@renamed" {
			j.log("  The copy installed before as %q had the wrong folder name: this one replaces it.", f.WasNamed)
		} else if strings.TrimSpace(l) == "@@double" {
			j.note("%s is also installed as %q, the wrong folder name an earlier version gave it. Remove that copy under Remove plugins (move any files of your own out of it first).", f.Title, f.WasNamed)
		} else {
			out = append(out, l)
		}
	})
	restore := "V=" + q(vst) + "; T=" + q(stage) + "; N=" + q(f.Name) + "; rm -rf \"$V/$N\"; if [ -e \"$T/.old\" ]; then mv \"$T/.old\" \"$V/$N\"; fi; rm -rf \"$T\""
	if err != nil || code != 0 {
		dev.Run(restore, nil, nil)
		return fmt.Errorf("moving it into %s failed (status %d) %v %s", VST2Dir, code, err, strings.Join(out, " "))
	}
	for rel, size := range f.sizes() {
		if got[rel] != size {
			dev.Run(restore, nil, nil)
			return fmt.Errorf("%s did not arrive intact (%d bytes, expected %d); the previous version, if any, is back", rel, got[rel], size)
		}
	}
	// the user's own files in the copy it replaces come along; until that has worked the old copy stays, ready to go back
	var kept []string
	code, err = dev.Run(keepScript(vst, stage, f), nil, func(l string) {
		if k, ok := strings.CutPrefix(l, "@@kept "); ok {
			kept = append(kept, k)
		} else {
			out = append(out, l)
		}
	})
	if err != nil || code != 0 {
		dev.Run(restore, nil, nil)
		return fmt.Errorf("your own files in the installed copy could not be carried over (status %d) %v %s; the installed version is back as it was", code, err, strings.Join(out, " "))
	}
	for _, k := range kept {
		j.log("  Your own files are kept: %s", k)
	}
	dev.Run("rm -rf "+q(stage)+"; sync", nil, nil)
	return nil
}

// keepScript copies the user's own files from the copy an update replaced (<stage>/.old) into the new one: everything under the
// f.Keep paths (the user's version wins over a shipped file of the same name), and in the f.KeepExtra folders the files the new
// version does not have. It prints "@@kept <what>" for each and fails when a copy fails.
func keepScript(vst, stage string, f NFolder) string {
	var b strings.Builder
	w := func(s string, a ...any) { fmt.Fprintf(&b, s+"\n", a...) }
	w("O=%s; D=%s; [ -d \"$O\" ] || exit 0", shQuote(stage+"/.old"), shQuote(vst+"/"+f.Name))
	w(`put() { mkdir -p "$(dirname "$D/$1")" && { cp -a "$O/$1" "$D/$1" 2>/dev/null || cp -r "$O/$1" "$D/$1"; }; }`)
	for _, k := range f.Keep {
		w(`K=%s; if [ -d "$O/$K" ]; then`, shQuote(k))
		w(`  mkdir -p "$D/$K" && { cp -a "$O/$K/." "$D/$K/" 2>/dev/null || cp -r "$O/$K/." "$D/$K/"; } || exit 7`)
		w(`  echo "@@kept $K"`)
		w(`elif [ -f "$O/$K" ]; then put "$K" || exit 7; echo "@@kept $K"; fi`)
	}
	for _, k := range f.KeepExtra {
		w(`K=%s; if [ -d "$O/$K" ]; then`, shQuote(k))
		w(`  n=$(cd "$O" && find "$K" -type f | { c=0; while IFS= read -r x; do [ -e "$D/$x" ] || { put "$x" || { echo fail; break; }; c=$((c + 1)); }; done; echo $c; })`)
		w(`  case "$n" in *fail*) exit 7 ;; 0) ;; *) echo "@@kept $n file(s) in $K that the new version does not have" ;; esac`)
		w(`fi`)
	}
	w("exit 0")
	return b.String()
}

// placePresets fills in the preset files a catalog release ships: they name the plugin's library with the installer's placeholder,
// "%payload-path%", which stands for the folder the plugin folder goes in.
func (f *NFolder) placePresets(vst string) error {
	var zr *zip.ReadCloser
	for i, e := range f.Entries {
		if e.Zip == "" || !strings.HasPrefix(e.Rel, "Presets/") || !strings.HasSuffix(strings.ToLower(e.Rel), ".xpl") || e.Size > 8<<20 {
			continue
		}
		if zr == nil {
			var err error
			if zr, err = zip.OpenReader(f.ZipPath); err != nil {
				return err
			}
			defer zr.Close()
		}
		for _, zf := range zr.File {
			if zf.Name != e.Zip {
				continue
			}
			b, err := readZipFile(zf, 8<<20)
			if err != nil {
				return err
			}
			if bytes.Contains(b, []byte("%payload-path%")) {
				b = bytes.ReplaceAll(b, []byte("%payload-path%"), []byte(xmlText(vst)))
				f.Entries[i] = NEntry{Rel: e.Rel, Data: b, Mode: e.Mode}
			}
		}
	}
	return nil
}

func xmlText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// dropDownloads deletes the phone's copies of catalog zips once an install is over.
func dropDownloads(pkgs []*Package) {
	for _, p := range pkgs {
		if p.Source == "catalog" {
			os.Remove(p.Path)
		}
	}
}

// RunNativeRemove deletes plugin folders from VST2 Plugins folders (MPC OS 3.10.1+). A folder there is the whole plugin, so it goes
// as a whole, Content (samples and the like it shipped with) included. MPC keeps running and forgets a plugin whose folder is gone;
// with restart it is restarted afterwards, which also unloads one that was still loaded on a track.
func RunNativeRemove(dev *Device, plans []VPlugin, j *Job, refresh func(), restart bool) (err error) {
	defer func() {
		if refresh != nil {
			refresh()
		}
		j.finish(err)
	}()
	if len(plans) == 0 {
		return errors.New("nothing selected")
	}
	for _, p := range plans {
		if p.Folder == "" || p.Folder == "." || p.Folder == ".." || strings.ContainsAny(p.Folder, "/\\\x00\n") || !strings.HasPrefix(p.Drive, "/") || strings.Contains(p.Drive, "..") {
			return fmt.Errorf("unsafe plugin folder %q", p.Folder)
		}
	}
	var failed []string
	for _, p := range plans {
		dir := strings.TrimRight(p.Drive, "/") + "/" + VST2Dir + "/" + p.Folder
		var out []string
		code, rerr := dev.Run("[ -f "+shQuote(dir+"/plugin.json")+" ] && rm -rf "+shQuote(dir)+" && sync", nil, func(l string) { out = append(out, l) })
		if rerr != nil || code != 0 {
			j.log("%s was not removed (status %d) %v %s", p.Folder, code, rerr, strings.Join(out, " "))
			failed = append(failed, p.Folder)
			continue
		}
		j.log("Removed %s", dir)
	}
	if restart && len(failed) < len(plans) {
		RestartMPC(dev, j)
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d could not be removed: %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

// warnSwitch says so in the log when MPC's settings have plugins switched off: the install worked, but nothing would show up.
func (d *Device) warnSwitch(j *Job) {
	if d.Info.Native && d.Info.Plugins310 == "off" {
		j.log("NOTE: External Plugin Support looks switched off on this MPC, so the plugins will not show up yet. On the MPC: Preferences > Enhancements (Beta), turn on Enable Enhancements and External Plugin Support. (MPC 3.11 switches it off by itself after a crash.)")
	}
}
