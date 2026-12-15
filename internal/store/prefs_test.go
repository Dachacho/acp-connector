package store

import "testing"

func TestPrefsMigrationAndQueueMentions(t *testing.T) {
	s := newTestStore(t)
	if _, found, err := s.GetPref(PrefPinnedModels); err != nil || found {
		t.Fatal(found, err)
	}
	if err := s.SetPref(PrefPinnedModels, "[]"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPrefs(map[string]string{PrefPinnedModels: `["claude::opus"]`, PrefDefaultDelegateProvider: "claude"}); err != nil {
		t.Fatal(err)
	}
	if value, ok, err := s.GetPref(PrefPinnedModels); err != nil || !ok || value != `["claude::opus"]` {
		t.Fatal(value, ok, err)
	}
	if all, err := s.ListPrefs(); err != nil || len(all) != 2 || all[PrefDefaultDelegateProvider] != "claude" {
		t.Fatal(all, err)
	}
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	q := QueuedPrompt{ID: "q", Content: "@opus", ModelMentions: `[{"token":"@opus"}]`}
	if err := s.Enqueue(th.ID, q); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.ListQueue(th.ID); err != nil || len(rows) != 1 || rows[0].ModelMentions != q.ModelMentions {
		t.Fatal(rows, err)
	}
}
