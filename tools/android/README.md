# MPC Installer for Android

Install, update and remove VST plugins on a modded Akai MPC or Force **from your phone**. No computer, no SSH commands: connect over
Wi-Fi, tick plugins from the catalog, press Install.

- **Full user manual (PDF, with pictures): [MPC-Installer-Android-Manual.pdf](MPC-Installer-Android-Manual.pdf)** (source: `manual/manual.html`)
- Works on Android 6.0 and later (built for Android 16, so Play Protect accepts it). 64-bit and 32-bit ARM phones, and x86_64 emulators.
- Installs to a card, USB drive or SSD under `/media` (it can create the `Synths` folder for you); the MPC's internal flash is
  hidden behind a wear warning. Registers the plugins with MPC by itself: nothing to put on the device.
- Also: remove plugins (your own files are kept), repair a plugin list that lost entries, clean up old settings backups, dark mode,
  plugin banners (tap one for the full details), community likes and works-for-me reports with ranking, and it reconnects and copies again if the phone cuts the connection mid-copy.
- Same program, same release zips and same `install.sh` as the desktop installer (`tools/desktop`); only the wrapper is new.

## MPC OS 3.10.1: the VST2 Plugins folder

MPC OS 3.10.1 loads third-party VST2 plugins itself, from a folder named `VST2 Plugins` at the top of any drive, in the format of
inMusic's [MPC Plugin Builder SDK](https://github.com/inmusic-software/mpc-plugin-builder-sdk) (`docs/plugin-folder-format.md`). When the
app connects it reads the running MPC's version (`/tmp/com.akaipro.mpc.version`) and, from 3.10.1 on, installs that way
(`tools/desktop/native.go`, `nativejob.go`):

- It lists the drives under `/media` (and `/nvme`) and whether each has a `VST2 Plugins` folder; **Create VST2 Plugins folder** makes one on
  the drive you pick (cards and USB drives first, the internal storage behind a warning).
- Catalog release zips (the Synths-folder kind, with `plugin-meta.xml`) are converted on the fly, like the SDK's `tools/legacy_convert.py`:
  the plugin folder keeps its files, gains `plugin.json` (name, manufacturer, version, `format: vst2`, kind, uid as a four-character code,
  `file32` or `file64`) and `version.xml`, loses `plugin-meta.xml` and `mpc-plugin.json`, and is named `<Manufacturer> - VST - <Name>`. The
  library's ELF header must match the MPC (32-bit or 64-bit). Zips made with the SDK go in as they are; when one is
  not laid out the way MPC needs but its files are right, the plugin folder is found anywhere in the zip, given the name MPC
  needs, its binaries located (by file name, else by ELF architecture) and plugin.json corrected, with `"format": "vst2"` added
  when missing (`tools/desktop/nativefind.go`). Each change is shown on the zip's row and in the install log.
- Each folder is streamed as a tar into `<drive>/.mpc-installer-stage`, moved into `VST2 Plugins` (an older copy is replaced, and put back
  if the new one's file sizes do not match), and MPC keeps running. **Restart MPC afterwards** is optional and remembered; removing offers it too (ticked by default).
  After a restart the app waits for MPC to come back and reconnects by itself if the restart took the connection down.
- An update keeps the user's own files: the manifest's `user_data` paths, and for an SDK plugin the files in `Content` the new version does
  not have (`keepScript`). A release's own `plugin.json` is used when it has one, `%payload-path%` in shipped presets is filled in, and an SDK
  1.2 zip's desktop builds (`macOS-*`, `windows-*`) are left out.
- MPC OS 3.11 takes being stopped before it handles SIGTERM for a crash and turns Enhancements off, so every stop and restart waits for that
  first (`settleMPC` in `mpcrestart.go`, after open-mpc's Plugin Manager). The state of the switches is read from MPC.settings.
- **Find my MPC** asks for `_inmusic-device._tcp` over mDNS (`discover.go`), as the SDK's `mpc_discover.py` does.
- Removing deletes the plugin's folder. Registering and MPC.settings backups are for the Synths method only.
- Plugins already in a Synths folder on a 3.10.1+ MPC are offered under Device tools (**Move old plugins to VST2 Plugins**,
  `tools/desktop/migrate.go`): each folder is converted on the device (`cp -a` into the staging folder, `plugin.json` and `version.xml`
  written from its `plugin-meta.xml`, the library's ELF header read with `od`), compared file by file with the original and moved into
  place. The page then asks whether to delete the old copies of those that moved; with MPC.settings present that is the usual removal
  (entry and folder, one MPC restart), otherwise the folders are deleted. Only folders moved in this session can be deleted that way. Old plugins can also be deleted without moving (`/api/migrate/delete`: folder and old-list entry, everything in the folder included).
- The page asks for a fresh catalog every five minutes (`/api/catalog?fresh=1`); the app sends the ETag, so nothing is downloaded when nothing
  changed. `added`, `updated`, `min_os`, `depends` and `conflicts` are read as well.
- The catalog is read from `https://open-mpc.github.io/catalog.json` (the project's new home), falling back to the old sd88me address. Its
  `devices` (`"mpc-sample"`), `verified_on` and `gen2_only` fields drive the MPC / Force | MPC Sample switch; the MPC Sample is told by its
  settings file (`MPC Sample/MPC Sample.settings`), and a Sample-only plugin is refused elsewhere (`CatPlugin.ForDevice`). A version's
  `vst2.folder` names its VST2 Plugins folder, used to tell what is installed.

Older, modded MPCs keep the Synths method; when both work, step 3 shows **Install method**.

**Remember this MPC** saves the address, password and the device's SSH key fingerprint in `remember.json` in the app's config folder (`os.UserConfigDir()`: inside the
app's private storage on Android), mode 0600, only after they connected; unticking deletes it. A device with another key is not sent the password until the person accepts the new key. An uploaded zip that installed is dropped
from the app; one that failed stays.

## Quick start

1. Download `mpc-installer-<version>-android.apk` from the project's releases and open it on the phone. Allow installing from your
   browser or Files app when Android asks.
2. Phone and MPC on the same Wi-Fi. Open **MPC Installer**, type the MPC's IP address and root password, tap **Connect**.
3. Tick plugins, choose the drive under **Install to** (tap **Create Synths folder** if it has none), tap **Install…**, confirm.
   Save your project first: MPC restarts. Keep the app open until it says Done.

Use at your own risk: plugins run as root on your device and can crash MPC or lose unsaved work. Unofficial; not affiliated with
Akai Professional.

# For developers

The MPC plugin installer (`tools/desktop`) on an Android phone or tablet. It is the same program: the same page, the same SSH
connection to the MPC, the same release zips and `install.sh`. Only the wrapper is new.

## How it works

- The Go installer is built for Android with no cgo and shipped inside the APK as `lib/<abi>/libmpcinstaller.so`. Android only lets
  an app run a program from its extracted native-library folder, so the manifest sets `extractNativeLibs="true"` and the program
  carries a `lib…so` name. arm64 is a real `GOOS=android` build; 32-bit ARM and x86_64 (emulators, Chromebooks) are static Linux
  builds, since Go needs cgo and the NDK for those on Android, and Android's kernel runs them the same way.
- `MainActivity` (the only Java file) starts it with `-no-browser`, reads the link it prints (`http://127.0.0.1:PORT/?t=TOKEN`) and
  shows that page full screen in a WebView. The page's "choose zips" opens the phone's file picker; links to guides open in the
  phone's browser. Back asks before quitting, since quitting stops a running install. The screen stays on while the app is open.
- What a phone lacks, the app passes in the environment: `MPC_DNS` (the network's DNS servers: Android has no `/etc/resolv.conf`, see
  `tools/desktop/dns.go`), `SSL_CERT_DIR` (Android's CA folders, for the catalog over HTTPS), `HOME` and `TMPDIR` (the app's own
  folders). Work folders left behind when Android ends the app are removed on the next start.
- `InstallService` (a foreground service, type dataSync, with a "MPC Installer is running" notification) runs while the app is
  open. Without it, Android 15+ cuts the network of an app that is not in front, and a copy failed with "software caused
  connection abort" when the person switched apps (user report, 2026-10-13). The installer also reconnects and copies again
  once when the connection drops during a copy, checks an idle connection still answers before using it (reconnecting for up
  to a minute when it does not, as after MPC restarts), and runs scripts that stop and start MPC so they finish on the device
  even if the connection drops (`tools/desktop`).
- Appearance: the page's three-way control (Match the system, Light, Dark) is stored by the app (`window.MPCApp`, SharedPreferences),
  not in the WebView's storage, because the page's address (a new port each start) and with it localStorage changes every launch.
  Choosing Light or Dark also recolours the status and navigation bars. With Match the system, the page follows `data-sys`
  (set by the app; more dependable in a WebView than `prefers-color-scheme`). The banners switch is stored the same way.
- Before a push, `python3 tools/desktop/check_page.py` checks that the page's scripts parse (CI runs it too): one stray quote
  in a string stops the whole page, which is how v1.0.0 shipped with a page where nothing worked.
- The phone must be on the same Wi-Fi as the MPC. Nothing about the device is stored, as on a computer. SSH keys are not used
  (there is no `~/.ssh` on a phone): log in with the root password, or none on a device without one.

## Build

```
tools/android/build_apk.sh 0.5.4 [out.apk]
```

Needs Go (the version in `tools/desktop/go.mod`), a JDK and either the Android SDK (`$ANDROID_HOME`, as on GitHub's runners) or
Ubuntu's packages (`apt install aapt dalvik-exchange zipalign apksigner android-sdk-platform-23`). No Gradle, no NDK. The app
targets Android 16 (`TARGET_SDK`, default 36) and runs on Android 6.0 (API 23) and later. It targets the current Android because
Play Protect blocks sideloaded apps that target an old one ("Unsafe app blocked", seen on a Galaxy S23 Ultra, 2026-10-13); it
compiles against any android.jar, since the two newer APIs it uses (the Android 13+ back callback, needed because apps targeting
16 no longer get `onBackPressed`, and the display cutout) are called through reflection. Edge to edge (forced from Android 15) is
handled by padding the page with the window insets.

The Java code uses API 26-35 classes (guarded by version checks), so `javac` needs an android.jar of API 35 or later: the SDK's,
or `ANDROID_COMPILE_JAR` on the Ubuntu route. There, aapt still links resources against API 23 (the old aapt cannot read newer
resource tables), and `manifest_fgs.py` (needs `pip install pyaxml`) adds the service's `foregroundServiceType`, which that aapt
cannot compile, to the binary manifest, checking that nothing else changed.

Signing: set `KEYSTORE` (PKCS12), `KEYSTORE_PASS` and `KEY_ALIAS` (default `mpc`). Without them the script signs with a throwaway key,
fine for trying a build, but Android installs an update only over an app signed with the same key, so releases must always use the
project's key. Make one once and keep it safe (losing it means users uninstall and reinstall to update):

```
keytool -genkeypair -keystore mpc-android.p12 -storetype PKCS12 -alias mpc -keyalg RSA -keysize 3072 -validity 10000 -dname "CN=MPC plugin installer"
base64 -w0 mpc-android.p12   # -> repository secret ANDROID_KEYSTORE_B64; the password -> ANDROID_KEYSTORE_PASS
```

The release workflow (`.github/workflows/desktop.yml`) builds the APK beside the desktop binaries when those secrets exist, and checks
on every pull request that the app still builds. `make_icons.py` redraws the launcher icon.

## Status

2026-10-13: tested by the author on a real MPC OS device from an Android phone (a Galaxy S23 Ultra); other devices and phones are untested, so reports and issues are welcome. The APK builds and verifies (v1/v2/v3 signatures, aligned); the bundled x86_64 program ran with `/etc`
hidden (as on Android) and fetched over HTTPS through `SSL_CERT_DIR`; the 32-bit ARM program ran under qemu; Go tests pass,
publishing it.
