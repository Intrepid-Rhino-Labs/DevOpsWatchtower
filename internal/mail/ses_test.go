package mail

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
)

type fakeSES struct {
	got *sesv2.SendEmailInput
	err error
}

func (f *fakeSES) SendEmail(_ context.Context, in *sesv2.SendEmailInput, _ ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error) {
	f.got = in
	return &sesv2.SendEmailOutput{}, f.err
}

func TestSESSendsOnePlainTextMessage(t *testing.T) {
	f := &fakeSES{}
	err := SES{Client: f, From: "watchtower@example.com"}.Send(Message{To: "a@example.com", Subject: "Sign in", Body: "Open this link"})
	if err != nil {
		t.Fatal(err)
	}
	in := f.got
	if aws.ToString(in.FromEmailAddress) != "watchtower@example.com" || len(in.Destination.ToAddresses) != 1 ||
		in.Destination.ToAddresses[0] != "a@example.com" {
		t.Errorf("addresses: from %q to %v", aws.ToString(in.FromEmailAddress), in.Destination.ToAddresses)
	}
	msg := in.Content.Simple
	if aws.ToString(msg.Subject.Data) != "Sign in" || aws.ToString(msg.Body.Text.Data) != "Open this link" || msg.Body.Html != nil {
		t.Errorf("content: %q / %q", aws.ToString(msg.Subject.Data), aws.ToString(msg.Body.Text.Data))
	}
}

func TestSESRefusesALineBreakInAHeader(t *testing.T) {
	f := &fakeSES{}
	if err := (SES{Client: f, From: "w@example.com"}).Send(Message{To: "a@example.com\r\nBcc: b@example.com", Subject: "x"}); err == nil || f.got != nil {
		t.Errorf("err %v, sent %v", err, f.got != nil)
	}
}

func TestSESReturnsTheError(t *testing.T) {
	f := &fakeSES{err: errors.New("MessageRejected")}
	if err := (SES{Client: f, From: "w@example.com"}).Send(Message{To: "a@example.com", Subject: "x"}); err == nil {
		t.Error("an SES error was swallowed")
	}
}
