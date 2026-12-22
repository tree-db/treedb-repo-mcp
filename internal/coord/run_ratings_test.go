package coord

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"treedb.dev/collections"
)

func everyRun(string) bool { return true }

func TestRunRatings(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	now := time.Unix(1_900_000_000, 0)
	svc.SetNowFunc(func() time.Time { return now })
	const key = "session:11111111-aaaa-bbbb-cccc-000000000001"
	get := func() (RunRating, int) {
		t.Helper()
		all, err := svc.RunRatings(everyRun)
		if err != nil {
			t.Fatal(err)
		}
		return all[key], len(all)
	}
	save := func(in RunRating, keepText bool) RunRating {
		t.Helper()
		in.Key = key
		out, err := svc.SaveRunRating(in, keepText)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	if _, err := svc.manager.OpenCollection(ColRunRatings); !errors.Is(err, collections.ErrCollectionNotFound) {
		t.Fatalf("the collection must not exist before the first rating: %v", err)
	}
	if out := save(RunRating{}, false); out.UpdatedAt != 0 {
		t.Errorf("nothing to remove: %+v", out)
	}
	if _, n := get(); n != 0 {
		t.Errorf("%d ratings", n)
	}

	save(RunRating{Rating: " Good ", Labels: []string{" slow ", "Slow", "", "docs"}, Note: " first "}, false)
	if r, n := get(); n != 1 || r.Rating != "good" || fmt.Sprint(r.Labels) != "[slow docs]" || r.Note != "first" || r.UpdatedAt != now.Unix() {
		t.Errorf("saved: %+v", r)
	}
	now = now.Add(time.Hour)
	save(RunRating{Rating: "bad", Note: "second"}, false)
	if r, n := get(); n != 1 || r.Rating != "bad" || r.Labels != nil || r.Note != "second" || r.UpdatedAt != now.Unix() {
		t.Errorf("a new save replaces everything: %+v", r)
	}
	save(RunRating{Rating: "good"}, true)
	save(RunRating{}, true)
	if r, _ := get(); r.Rating != "" || r.Note != "second" {
		t.Errorf("the note must stay: %+v", r)
	}

	for name, in := range map[string]RunRating{
		"no key": {Rating: "good"}, "long key": {Key: strings.Repeat("k", maxRunKeyBytes+1), Rating: "good"},
		"rating": {Key: key, Rating: "ok"}, "long note": {Key: key, Note: strings.Repeat("é", MaxRunNoteRunes+1)},
		"long label":   {Key: key, Labels: []string{strings.Repeat("l", MaxRunLabelRunes+1)}},
		"labels":       {Key: key, Labels: strings.Split("a b c d e f g h i j k", " ")},
		"secret":       {Key: key, Note: "token ghp_" + strings.Repeat("aB3dE6", 6)},
		"label secret": {Key: key, Labels: []string{"ghp_" + strings.Repeat("aB3", 12)}},
	} {
		if _, err := svc.SaveRunRating(in, false); !errors.Is(err, ErrInvalidRunRating) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if r, _ := get(); r.Note != "second" {
		t.Errorf("a refused save must not change anything: %+v", r)
	}

	if some, err := svc.RunRatings(func(k string) bool { return k != key }); err != nil || len(some) != 0 {
		t.Errorf("only the ratings that were asked for: %v %v", some, err)
	}

	// A read-only service shows ratings and refuses new ones.
	if err := svc.manager.FlushAll(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenOnManager(svc.manager, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if all, err := ro.RunRatings(everyRun); err != nil || all[key].Note != "second" {
		t.Errorf("read-only: %+v %v", all, err)
	}
	if _, err := ro.SaveRunRating(RunRating{Key: key, Rating: "good"}, false); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("read-only save: %v", err)
	}

	if out := save(RunRating{}, false); out.UpdatedAt != 0 {
		t.Errorf("removed: %+v", out)
	}
	if _, n := get(); n != 0 {
		t.Errorf("%d ratings after removal", n)
	}
}

func TestRunRatings_ReadOnlyWithoutCollection(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ro, err := OpenOnManager(svc.manager, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if all, err := ro.RunRatings(everyRun); err != nil || len(all) != 0 {
		t.Errorf("%v %v", all, err)
	}
	if _, err := svc.manager.OpenCollection(ColRunRatings); !errors.Is(err, collections.ErrCollectionNotFound) {
		t.Errorf("reading must not create the collection: %v", err)
	}
}
