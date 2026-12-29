package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// graphBoth answers both questions of a scheduled publish: who may publish, and
// who may be mailed.
type graphBoth struct {
	mail   noticeServer
	grants *fakeGrants
}

func (g graphBoth) Execute(ctx context.Context, q string, v map[string]any) (json.RawMessage, error) {
	if q == mayPublishQuery {
		return g.grants.Execute(ctx, q, v)
	}
	return g.mail.Execute(ctx, q, v)
}

// A publish at a set time mails whoever made the draft.
func TestNoticeScheduledPublish(t *testing.T) {
	r := newScheduleRig(t, plainFiles())
	r.draft(t, map[string]string{"plan.md": with(plainFiles()["plan.md"], "One.", "One, later.")})
	people := testPeople()
	may := map[string][]string{camID: {mayReadHandler}}
	mail := &fakeMail{broken: map[string]bool{}}
	r.s.signs.mail, r.s.signs.people = mail, people
	r.s.graph = graphBoth{noticeServer{people: people, may: may, disabled: map[string]bool{}}, r.grants}
	r.s.notices.configure(Config{Notify: true})
	r.schedule(t)
	r.tend(t, 2*time.Hour)
	r.s.notices.sending.Wait()
	if len(mail.sent) != 1 || mail.sent[0].to != "cam@example.com" {
		t.Fatalf("mail = %+v", mail.sent)
	}
}
