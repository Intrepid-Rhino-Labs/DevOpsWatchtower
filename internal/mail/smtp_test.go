package mail_test

import (
	"testing"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
)

// A caller sends again what failed, so a message the server took is never an error.
func TestAMessageTheServerTookIsSentEvenIfItThenHangsUp(t *testing.T) {
	srv, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.HangUp = true
	if err := (mail.SMTP{Addr: srv.Addr(), From: "wt@localhost"}).Send(mail.Message{To: "ops@example.com", Subject: "s", Body: "b"}); err != nil {
		t.Errorf("send = %v, with %d messages taken", err, len(srv.Messages()))
	}
}
