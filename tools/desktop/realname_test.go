package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const synths = `{"name":"Acid","manufacturer":"- Synths","uid":"0x41634964","file":"acid.so","format":"vst2","numOutputs":2,"mine":[1,2]}`

// misnamed is a release like M-One+ 0.1.2: plugin.json says "- Synths", the library and everything else in the zip say "Acme".
func misnamed(t *testing.T, catalog bool, pj, lib string) *Package {
	t.Helper()
	top, skin := "Acid-1.0", "Acme - VST - Acid"
	d := top + "/portable/" + skin + "/"
	ents := []zent{{d + "plugin.json", 0, pj}, {d + "acid.so", 0, lib}, {d + "Content/ROMs/README.txt", 0, "put your ROM here"}, {d + "Plugin Skins/TUI.json", 0, "{}"}}
	if catalog {
		ents = append(ents, zent{top + "/install.sh", 0o755, newInstall}, zent{top + "/uninstall.sh", 0o755, "#!/bin/sh\n"}, zent{top + "/SHA256SUMS", 0, ""}, zent{top + "/plugin_list.awk", 0, ""},
			zent{top + "/mpc-plugin.json", 0, manifest("acid", skin, "1.0", func(m *Manifest) { m.UserData = []string{"Content/ROMs"} })}, zent{d + "mpc-plugin.json", 0, "{}"},
			zent{d + "plugin-meta.xml", 0, `<PLUGIN name="Acid" manufacturer="Acme" file="%payload-path%/` + skin + `/acid.so" uid="41634964" isInstrument="1"/>`})
	}
	p, err := OpenPackage(writeZip(t, t.TempDir(), ents), "upload")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func libSaying(s ...string) string { return elf(0x28) + "\x00" + strings.Join(s, "\x00") + "\x00" }

func TestFolderIsNamedAsThePluginItselfSays(t *testing.T) {
	for _, catalog := range []bool{true, false} {
		one := func(pj, lib string) NFolder {
			t.Helper()
			p := misnamed(t, catalog, pj, lib)
			if p.Native == catalog {
				t.Fatalf("native %v", p.Native)
			}
			fs, err := p.NativeFolders("armv7l")
			if err != nil {
				t.Fatal(err)
			}
			return fs[0]
		}
		f := one(synths, libSaying("Acme", "Acid"))
		pj := pjOf(t, f)
		if f.Name != "Acme - VST - Acid" || pj["manufacturer"] != "Acme" || pj["file"] != "acid.so" || pj["mine"] == nil || f.WasNamed != "- Synths - VST - Acid" {
			t.Errorf("catalog %v: %q was %q %v", catalog, f.Name, f.WasNamed, pj)
		}
		if !strings.Contains(strings.Join(f.Notes, "\n"), `the plugin itself says "Acme"`) {
			t.Errorf("not said: %q", f.Notes)
		}
		// as in M-One+: numbers, not a zero byte, before the string, and the same text inside another string earlier on
		if f := one(synths, elf(0x28)+"xAcme\x00\xff\xff\xffAcme\x00\x00Acid\x00"); f.Name != "Acme - VST - Acid" {
			t.Errorf("catalog %v, after numbers: %q", catalog, f.Name)
		}
		// the library agrees with plugin.json, or does not tell: plugin.json is believed, as before
		for _, lib := range []string{libSaying("- Synths", "Acme", "Acid"), libSaying("Acid"), libSaying("xAcme"), elf(0x28)} {
			if f := one(synths, lib); f.Name != "- Synths - VST - Acid" || f.WasNamed != "" {
				t.Errorf("catalog %v, library %q: %q", catalog, lib[64:], f.Name)
			}
		}
		if f := one(strings.Replace(synths, `"Acid"`, `"Acid Demo"`, 1), libSaying("Acme", "Acid")); f.Name != "Acme - VST - Acid" {
			t.Errorf("wrong name and manufacturer: %q", f.Name)
		}
	}
}

func TestWronglyNamedCopyIsReplacedAndMissingROMsAreSaid(t *testing.T) {
	_, cfg, usb, _ := nativeDevice(t)
	d, err := Dial("127.0.0.1", "secret", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.MakeVST2(usb)
	drive, _ := d.Info.vdrive(usb)
	vst := filepath.Join(usb, VST2Dir)
	wrong, right := filepath.Join(vst, "- Synths - VST - Acid"), filepath.Join(vst, "Acme - VST - Acid")
	install := func() *Job {
		t.Helper()
		j := &Job{ID: "n"}
		if err := RunNativeInstall(d, drive, []Item{{Pkg: misnamed(t, true, synths, libSaying("Acme", "Acid"))}}, t.TempDir(), j, nil); err != nil {
			t.Fatal(err, jobLog(j))
		}
		return j
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	j := install()
	if n := j.noteList(); len(n) != 1 || !strings.Contains(n[0], "Acme - VST - Acid/Content/ROMs") {
		t.Errorf("an empty ROM folder must be said: %q", n)
	}
	// what 1.8.0 and 1.9.0 left behind, with the user's ROM in it
	if err := os.Rename(right, wrong); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(wrong, "Content", "ROMs", "my.bin"), []byte("mine"), 0o644)
	j = install()
	if exists(wrong) || !exists(filepath.Join(right, "Content", "ROMs", "my.bin")) {
		t.Errorf("the old copy must be replaced and its ROM kept:\n%s", jobLog(j))
	}
	if len(j.noteList()) != 0 {
		t.Errorf("the ROM is there: %q", j.noteList())
	}
	// both there: the wrong one is not touched, but said
	os.MkdirAll(wrong, 0o755)
	os.WriteFile(filepath.Join(wrong, "acid.so"), []byte("x"), 0o644)
	if n := install().noteList(); len(n) != 1 || !strings.Contains(n[0], "- Synths - VST - Acid") || !exists(wrong) {
		t.Errorf("two copies: %q", n)
	}
}
