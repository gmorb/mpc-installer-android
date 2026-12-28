package main

// The names a plugin really goes by. Once a plugin is loaded, MPC looks for its screen (Plugin Skins) in the folder
// "<Manufacturer> - VST - <Name>" made from the strings the library reports, not from plugin.json (SDK, plugin-folder-format.md).
// A plugin.json that says something else gives a plugin that plays but shows no screen of its own. The library cannot be run here,
// but the strings it reports are in it as C strings: when it holds the name from plugin-meta.xml or the package's folder and not
// the one in plugin.json, plugin.json is the one that is wrong.

import (
	"archive/zip"
	"bytes"
	"fmt"
	"path"
	"regexp"
	"strings"
)

const maxLibrary = 256 << 20

// splitFolderName reads "<Manufacturer> - VST - <Name>".
func splitFolderName(folder string) (manufacturer, name string) {
	if m, n, ok := strings.Cut(folder, " - VST - "); ok {
		return strings.TrimSpace(m), strings.TrimSpace(n)
	}
	return "", ""
}

// holdsString finds s in lib as a whole C string: ended by a zero byte, and not the tail of a longer text. What comes before can be
// any other constant, since compilers place strings beside numbers.
func holdsString(lib []byte, s string) bool {
	want := []byte(s + "\x00")
	for at := 0; ; {
		i := bytes.Index(lib[at:], want)
		if i < 0 {
			return false
		}
		at += i
		if at == 0 || lib[at-1] < 0x20 || lib[at-1] >= 0x7f {
			return true
		}
		at++
	}
}

// realName returns the first of others that the library lib holds as a whole C string, when it does not hold said at all; else said.
func realName(lib []byte, said string, others ...string) string {
	said = strings.TrimSpace(said)
	if len(lib) == 0 || (said != "" && bytes.Contains(lib, []byte(said))) {
		return said
	}
	for _, o := range others {
		o = strings.TrimSpace(o)
		// a short name turns up in a library by chance
		if len(o) >= 3 && o != said && holdsString(lib, o) {
			return o
		}
	}
	return said
}

// correctNames checks pj's manufacturer and name against the library bin (a zip entry). alts are the {manufacturer, name} pairs
// other files of the package give. It returns the plugin.json values to change (none: plugin.json is right, or nothing better is
// known) and a line for the log.
func correctNames(bin *zip.File, pj *pluginJSON, alts ...[2]string) (map[string]string, string) {
	differs := false
	for _, a := range alts {
		differs = differs || (a[0] != "" && a[0] != strings.TrimSpace(pj.Manufacturer)) || (a[1] != "" && a[1] != strings.TrimSpace(pj.Name))
	}
	if bin == nil || !differs || bin.UncompressedSize64 > maxLibrary {
		return nil, ""
	}
	lib, err := readZipFile(bin, maxLibrary)
	if err != nil {
		return nil, ""
	}
	var ms, ns []string
	for _, a := range alts {
		ms, ns = append(ms, a[0]), append(ns, a[1])
	}
	set := map[string]string{}
	var said []string
	if m := realName(lib, pj.Manufacturer, ms...); m != strings.TrimSpace(pj.Manufacturer) {
		said = append(said, fmt.Sprintf("manufacturer %q, but the plugin itself says %q", pj.Manufacturer, m))
		set["manufacturer"], pj.Manufacturer = m, m
	}
	if n := realName(lib, pj.Name, ns...); n != strings.TrimSpace(pj.Name) {
		said = append(said, fmt.Sprintf("name %q, but the plugin itself says %q", pj.Name, n))
		set["name"], pj.Name = n, n
	}
	if len(set) == 0 {
		return nil, ""
	}
	return set, "plugin.json gave the " + strings.Join(said, " and the ") + ": put right, or MPC would not find the plugin's screen"
}

// romDirs lists the folders of a plugin meant for ROM files the user has to supply ("Content/ROMs", "roms").
var romDirRe = regexp.MustCompile(`(?i)^roms?$`)

func (f NFolder) romDirs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		if romDirRe.MatchString(path.Base(d)) && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	for _, k := range f.Keep {
		add(k)
	}
	for _, e := range f.Entries {
		if e.Dir {
			add(e.Rel)
		}
		for d := path.Dir(e.Rel); d != "." && d != "/"; d = path.Dir(d) {
			add(d)
		}
	}
	return out
}

// warnROMs says so when a plugin's ROM folder has nothing in it but a readme after an install: such a plugin stays silent or does
// not load at all, which looks like a failed install.
func warnROMs(dev *Device, drive VDrive, f NFolder, j *Job) {
	for _, d := range f.romDirs() {
		dir := drive.Folder() + "/" + f.Name + "/" + d
		files := 0
		code, err := dev.Run("D="+shQuote(dir)+"; if [ -d \"$D\" ]; then find \"$D\" -type f; fi", nil, func(l string) {
			b := strings.ToLower(path.Base(strings.TrimSpace(l)))
			if b != "." && !strings.HasPrefix(b, ".") && !strings.HasPrefix(b, "readme") && !strings.HasSuffix(b, ".txt") && !strings.HasSuffix(b, ".md") {
				files++
			}
		})
		if err == nil && code == 0 && files == 0 {
			j.note("%s has no ROM files yet, so it may not load or may stay silent. Put your own in %s/%s/%s on %s, then restart the MPC.", f.Title, VST2Dir, f.Name, d, drive.Label)
		}
	}
}
