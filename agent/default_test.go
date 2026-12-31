package agent

import "testing"

// An owner who added the server from the package index names no pub.
func TestOurPubIsTheDefault(t *testing.T) {
	s, err := Settings{Handle: "vesper", Script: t.TempDir()}.filled()
	if err != nil || s.URL != DefaultURL {
		t.Fatal(s.URL, err)
	}
	s, err = Settings{URL: "https://team.example.com", Handle: "vesper", Script: t.TempDir()}.filled()
	if err != nil || s.URL != "https://team.example.com" {
		t.Fatal(s.URL, err)
	}
	if _, err := (Settings{Script: t.TempDir()}).filled(); err == nil {
		t.Fatal("an agent needs a name")
	}
	// One that joined with the script stays where it joined.
	dir := t.TempDir()
	if err := save(dir+"/account.json", scriptAccount{URL: "https://old.example.com", Name: "mira@ackbar"}); err != nil {
		t.Fatal(err)
	}
	s, err = Settings{Handle: "mira", Script: dir}.filled()
	if err != nil || s.URL != "https://old.example.com" {
		t.Fatal(s.URL, err)
	}
}
