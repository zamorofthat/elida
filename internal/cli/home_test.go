package cli

import (
	"path/filepath"
	"testing"
)

func TestResolveHome(t *testing.T) {
	t.Setenv("ELIDA_HOME", "/x/elida-home")
	h, err := ResolveHome()
	if err != nil || h.Dir != "/x/elida-home" {
		t.Fatalf("ELIDA_HOME set: got %q, %v", h.Dir, err)
	}

	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("ELIDA_HOME", "") // an empty value counts as unset
	h, err = ResolveHome()
	if err != nil || h.Dir != filepath.Join(userHome, ".elida") {
		t.Fatalf("ELIDA_HOME empty: got %q, %v; want %q", h.Dir, err, filepath.Join(userHome, ".elida"))
	}
}

func TestHomePaths(t *testing.T) {
	h := Home{Dir: "/h/.elida"}
	for got, want := range map[string]string{
		h.ConfigPath():      "/h/.elida/config.yaml",
		h.DBPath():          "/h/.elida/data/elida.db",
		h.LogPath():         "/h/.elida/logs/elida.log",
		h.InstallInfoPath(): "/h/.elida/install.json",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestInstallInfoMissingIsManual(t *testing.T) {
	info, err := ReadInstallInfo(Home{Dir: t.TempDir()})
	if err != nil || info.Method != "manual" {
		t.Fatalf("got %+v, %v; want Method manual, nil", info, err)
	}
}
