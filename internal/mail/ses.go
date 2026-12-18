package mail

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
)

// SESAPI is the one SES call the sender makes, so tests can stand in for it.
type SESAPI interface {
	SendEmail(context.Context, *sesv2.SendEmailInput, ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error)
}

// SES sends through Amazon SES's API with the host's own AWS credentials, such as an EC2 instance role,
// so no SMTP password is stored anywhere. The role needs ses:SendEmail on the From address's identity.
type SES struct {
	Client SESAPI
	From   string
}

// NewSES makes a sender with the default AWS credential chain in region.
func NewSES(ctx context.Context, region, from string) (SES, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return SES{}, err
	}
	return SES{Client: sesv2.NewFromConfig(cfg), From: from}, nil
}

func (s SES) Send(m Message) error {
	if strings.ContainsAny(m.To, "\r\n") || strings.ContainsAny(m.Subject, "\r\n") {
		return fmt.Errorf("mail: header holds a line break")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	utf8 := aws.String("UTF-8")
	_, err := s.Client.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(s.From),
		Destination:      &types.Destination{ToAddresses: []string{m.To}},
		Content: &types.EmailContent{Simple: &types.Message{
			Subject: &types.Content{Data: aws.String(m.Subject), Charset: utf8},
			Body:    &types.Body{Text: &types.Content{Data: aws.String(m.Body), Charset: utf8}},
		}},
	})
	if err != nil {
		return fmt.Errorf("mail: SES: %w", err)
	}
	return nil
}
