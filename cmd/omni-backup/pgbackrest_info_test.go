package main

import "testing"

const pgBackRestInfoFixture = `[{"name":"omni","status":{"code":0,"message":"ok"},"db":[
 {"id":1,"system-id":"11111111111111111111111111111111","version":"17"},
 {"id":2,"system-id":"22222222222222222222222222222222","version":"18"}],
 "backup":[
  {"label":"20260101-120000F","type":"full","timestamp":{"start":1767232800,"stop":1767232900},"database":{"id":2},"annotation":{"timescaledb":"2.32.0"}},
  {"label":"20260102-120000F","type":"full","timestamp":{"start":1767319200,"stop":1767319300},"database":{"id":2},"annotation":{"timescaledb":"2.32.3"},"error":true},
  {"label":"20260103-120000F","type":"full","timestamp":{"start":1767405600,"stop":1767405700},"database":{"id":2},"annotation":{"timescaledb":"2.32.3"}},
  {"label":"20260104-120000F","type":"full","timestamp":{"start":1767492000,"stop":1767492100},"database":{"id":1},"annotation":{"timescaledb":"2.31.0"}}
]}]`

func TestNewestUsableBackup_PicksNewestNonErroredOfMajor(t *testing.T) {
	b, ok, err := newestUsableBackup([]byte(pgBackRestInfoFixture), "18")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if b.Label != "20260103-120000F" || b.Stop.Unix() != 1767405700 || b.TimescaleDB != "2.32.3" {
		t.Errorf("got %+v", b)
	}
	b17, ok, err := newestUsableBackup([]byte(pgBackRestInfoFixture), "17")
	if err != nil || !ok || b17.Label != "20260104-120000F" {
		t.Errorf("major 17: %+v ok=%v err=%v", b17, ok, err)
	}
	if _, ok, _ := newestUsableBackup([]byte(pgBackRestInfoFixture), "19"); ok {
		t.Error("major 19 found a backup")
	}
}

func TestNewestUsableBackup_StatusAndEmpty(t *testing.T) {
	for _, doc := range []string{
		`[{"name":"omni","status":{"code":1,"message":"missing stanza path"},"db":[],"backup":[]}]`,
		`[{"name":"omni","status":{"code":2,"message":"no valid backups"},"db":[],"backup":[]}]`,
		`[{"name":"omni","status":{"code":0},"db":[{"id":1,"version":"18"}],"backup":[]}]`,
		`[]`,
	} {
		if _, ok, err := newestUsableBackup([]byte(doc), "18"); err != nil || ok {
			t.Errorf("%s: ok=%v err=%v, want no backup, no error", doc, ok, err)
		}
	}
}

func TestNewestUsableBackup_Errors(t *testing.T) {
	if _, _, err := newestUsableBackup([]byte(`{not json`), "18"); err == nil {
		t.Error("malformed JSON: no error")
	}
	if _, _, err := newestUsableBackup([]byte(`[{"status":{"code":3}}]`), "18"); err == nil {
		t.Error("status 3: no error")
	}
	if _, _, err := newestUsableBackup([]byte(`[{"status":{"code":9}}]`), "18"); err == nil {
		t.Error("status 9: no error")
	}
}

func TestPgMajor(t *testing.T) {
	if got := pgMajor(180001); got != "18" {
		t.Errorf("pgMajor(180001) = %q, want 18", got)
	}
	if got := pgMajor(170006); got != "17" {
		t.Errorf("pgMajor(170006) = %q, want 17", got)
	}
}
