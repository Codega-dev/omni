package sign

import (
	"math/rand"
	"reflect"
	"testing"
	"time"
)

var t0 = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

func sig(id, email string, min int, fp string) Event {
	return Event{ID: id, Kind: KindSigned, Email: email, At: at(min), Fingerprint: fp, Meaning: "approved"}
}

func wd(id, email string, min int, ref string) Event {
	return Event{ID: id, Kind: KindWithdrawn, Email: email, At: at(min), RefersTo: ref}
}

func req(emails ...string) Requirement {
	return Requirement{Status: Required, Signers: normaliseSigners(emails)}
}

func emailsOf(es []Event) []string {
	var out []string
	for _, e := range es {
		out = append(out, NormaliseEmail(e.Email))
	}
	return out
}

func TestDerive(t *testing.T) {
	const fp = "v1:now"
	tests := []struct {
		name     string
		req      Requirement
		events   []Event
		counting []string
		missing  []string
		stale    map[string]Reason
		ok       bool
	}{
		{"nobody signed", req("a@x.test", "b@x.test"), nil, nil, []string{"a@x.test", "b@x.test"}, nil, false},
		{"all signed", req("a@x.test", "b@x.test"),
			[]Event{sig("1", "a@x.test", 1, fp), sig("2", "B@X.test", 2, fp)},
			[]string{"a@x.test", "b@x.test"}, nil, nil, true},
		{"one missing", req("a@x.test", "b@x.test"),
			[]Event{sig("1", "a@x.test", 1, fp)},
			[]string{"a@x.test"}, []string{"b@x.test"}, nil, false},
		{"page changed", req("a@x.test"),
			[]Event{sig("1", "a@x.test", 1, "v1:old")},
			nil, []string{"a@x.test"}, map[string]Reason{"a@x.test": ReasonPageChanged}, false},
		{"withdrawn", req("a@x.test"),
			[]Event{sig("1", "a@x.test", 1, fp), wd("2", "a@x.test", 2, "1")},
			nil, []string{"a@x.test"}, map[string]Reason{"a@x.test": ReasonWithdrawn}, false},
		{"signed again after withdrawal", req("a@x.test"),
			[]Event{sig("1", "a@x.test", 1, fp), wd("2", "a@x.test", 2, "1"), sig("3", "a@x.test", 3, fp)},
			[]string{"a@x.test"}, nil, nil, true},
		{"no longer required", req("a@x.test"),
			[]Event{sig("1", "a@x.test", 1, fp), sig("2", "gone@x.test", 2, fp)},
			[]string{"a@x.test"}, nil, map[string]Reason{"gone@x.test": ReasonNoLongerRequired}, true},
		{"no longer required beats changed", req("a@x.test"),
			[]Event{sig("2", "gone@x.test", 2, "v1:old")},
			nil, []string{"a@x.test"}, map[string]Reason{"gone@x.test": ReasonNoLongerRequired}, false},
		{"nothing required, old signature", Requirement{Status: None},
			[]Event{sig("1", "a@x.test", 1, fp)},
			nil, nil, map[string]Reason{"a@x.test": ReasonNoLongerRequired}, true},
		{"nothing required, no rows", Requirement{Status: None}, nil, nil, nil, nil, true},
		{"latest row wins, older fingerprint after newer", req("a@x.test"),
			[]Event{sig("1", "a@x.test", 5, "v1:old"), sig("2", "a@x.test", 1, fp)},
			nil, []string{"a@x.test"}, map[string]Reason{"a@x.test": ReasonPageChanged}, false},
		{"tie in time, withdrawal wins", req("a@x.test"),
			[]Event{sig("9", "a@x.test", 1, fp), wd("1", "a@x.test", 1, "9")},
			nil, []string{"a@x.test"}, map[string]Reason{"a@x.test": ReasonWithdrawn}, false},
		{"published rows say nothing", req("a@x.test"),
			[]Event{{ID: "p", Kind: KindPublished, Email: "a@x.test", At: at(9), Fingerprint: fp}},
			nil, []string{"a@x.test"}, nil, false},
		{"rows without email ignored", req("a@x.test"),
			[]Event{sig("1", " ", 1, fp)}, nil, []string{"a@x.test"}, nil, false},
		{"unknown requirement", Requirement{},
			[]Event{sig("1", "a@x.test", 1, fp)},
			[]string{"a@x.test"}, nil, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := append([]Event(nil), tc.events...)
			st := Derive(tc.req, fp, tc.events)
			if !reflect.DeepEqual(emailsOf(st.Counting), tc.counting) {
				t.Errorf("counting = %v, want %v", emailsOf(st.Counting), tc.counting)
			}
			if !reflect.DeepEqual(st.Missing, tc.missing) {
				t.Errorf("missing = %v, want %v", st.Missing, tc.missing)
			}
			got := map[string]Reason{}
			for _, s := range st.Stale {
				got[NormaliseEmail(s.Event.Email)] = s.Reason
			}
			if len(got) != len(tc.stale) || (len(got) > 0 && !reflect.DeepEqual(got, tc.stale)) {
				t.Errorf("stale = %v, want %v", got, tc.stale)
			}
			if st.Satisfied != tc.ok {
				t.Errorf("satisfied = %v, want %v", st.Satisfied, tc.ok)
			}
			if !reflect.DeepEqual(before, tc.events) {
				t.Error("Derive modified its input")
			}
		})
	}
}

func TestDeriveBlankFingerprintMatchesNothing(t *testing.T) {
	st := Derive(req("a@x.test"), "", []Event{sig("1", "a@x.test", 1, "")})
	if st.Satisfied || len(st.Counting) != 0 {
		t.Fatalf("a blank fingerprint must not count: %+v", st)
	}
	st = Derive(req("a@x.test"), "v1:now", []Event{sig("1", "a@x.test", 1, "")})
	if st.Satisfied {
		t.Fatal("a legacy row with no fingerprint must not count")
	}
}

// TestDeriveOrderIndependent shuffles generated histories, with many ties in
// time, and requires one answer.
func TestDeriveOrderIndependent(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	people := []string{"a@x.test", "B@x.test", "c@x.test", "d@x.test"}
	fps := []string{"v1:now", "v1:old", ""}
	for i := 0; i < 400; i++ {
		var evs []Event
		for n := rng.Intn(14); n > 0; n-- {
			e := Event{
				ID:    string(rune('a' + rng.Intn(6))),
				Email: people[rng.Intn(len(people))],
				At:    at(rng.Intn(3)),
				Seq:   rng.Intn(3),
			}
			switch rng.Intn(5) {
			case 0:
				e.Kind = KindWithdrawn
			case 1:
				e.Kind = KindPublished
			default:
				e.Kind = KindSigned
				e.Fingerprint = fps[rng.Intn(len(fps))]
			}
			if rng.Intn(3) == 0 { // rows that differ only in a later field
				e.Name = string(rune('p' + rng.Intn(3)))
			}
			evs = append(evs, e)
		}
		r := req("a@x.test", "b@x.test", "c@x.test")
		want := Derive(r, "v1:now", evs)
		for k := 0; k < 6; k++ {
			rng.Shuffle(len(evs), func(a, b int) { evs[a], evs[b] = evs[b], evs[a] })
			if got := Derive(r, "v1:now", evs); !reflect.DeepEqual(got, want) {
				t.Fatalf("order changed the answer\nevents: %+v\nwant: %+v\ngot:  %+v", evs, want, got)
			}
		}
	}
}

// TestDeriveSeqBeatsTheClock: a person's rows recorded in the same instant, or
// by a clock that went back, are still in the order they were recorded.
func TestDeriveSeqBeatsTheClock(t *testing.T) {
	first, gone, again := sig("z", "a@x.test", 5, "v1:now"), wd("y", "a@x.test", 5, "z"), sig("a", "a@x.test", 4, "v1:now")
	first.Seq, gone.Seq, again.Seq = 1, 2, 3
	if st := Derive(req("a@x.test"), "v1:now", []Event{again, first, gone}); !st.Satisfied || st.Counting[0].ID != "a" {
		t.Errorf("signing again after a withdrawal does not count: %+v", st)
	}
	if st := Derive(req("a@x.test"), "v1:now", []Event{gone, first}); st.Satisfied || st.Stale[0].Reason != ReasonWithdrawn {
		t.Errorf("a withdrawal in the same instant does not count: %+v", st)
	}
}
