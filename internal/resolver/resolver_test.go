package resolver

import "testing"

func TestTangledPullRepo(t *testing.T) {
	repo := "at://did:plc:owner/sh.tangled.repo/3mcrg2wxh3422"
	for _, c := range []struct {
		record map[string]interface{}
		want   string
	}{
		{map[string]interface{}{"target": map[string]interface{}{"repo": repo, "repoDid": "did:plc:repo"}}, repo},
		{map[string]interface{}{"target": map[string]interface{}{"repo": "did:plc:repo"}}, ""}, // the repo's own DID
		{map[string]interface{}{"repo": repo}, repo},                                           // older records
		{map[string]interface{}{"target": nil}, ""},
	} {
		if got := tangledPullRepo(c.record); got != c.want {
			t.Errorf("%v: %q, want %q", c.record, got, c.want)
		}
	}
}

func TestTangledRepoName(t *testing.T) {
	if got := tangledRepoName(map[string]interface{}{"name": "ocaml-forester"}, "3mjzbu2feiq22"); got != "ocaml-forester" {
		t.Errorf("named: %q", got)
	}
	if got := tangledRepoName(map[string]interface{}{}, "project-pterodactyl"); got != "project-pterodactyl" {
		t.Errorf("older, keyed by name: %q", got)
	}
	if got := tangledRepoName(map[string]interface{}{}, "3mjzbu2feiq22"); got != "" {
		t.Errorf("no name, TID key: %q", got)
	}
}
