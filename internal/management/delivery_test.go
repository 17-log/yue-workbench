package management

import (
	"context"
	"errors"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type mailFunc func(context.Context, string, string, string) error

func (f mailFunc) Send(ctx context.Context, to, subject, body string) error {
	return f(ctx, to, subject, body)
}

func TestInvitationDeliveryRetryAndExclusiveClaim(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir()})
	p := httptest.NewServer(s.Handler())
	defer p.Close()
	s.Config.PublicURL = p.URL
	code := protocol.Token()
	if err := s.Bootstrap("Delivery", "管理员", code, 0); err != nil {
		t.Fatal(err)
	}
	c := *p.Client()
	c.Jar, _ = cookiejar.New(nil)
	requestPreview(t, &c, p.URL, "POST", "/preview/login", "", map[string]string{"account": "admin", "code": code}, 200, nil)
	var invitation invitation
	requestPreview(t, &c, p.URL, "POST", "/api/v1/tenant/members/invitations", "",
		inviteInput{Email: "to@example.test", Name: "受邀成员", Roles: []string{"member"}}, 201, &invitation)
	now := time.Now()
	first := mailFunc(func(ctx context.Context, to, subject, body string) error {
		if to != "to@example.test" || !strings.Contains(body, "/#invite="+s.invitationToken(invitation.ID)) {
			t.Error("wrong invitation delivery")
		}
		return errors.New("synthetic transient SMTP failure")
	})
	if worked, err := s.deliverNextInvite(t.Context(), first, now); err != nil || !worked {
		t.Fatalf("first attempt %v %v", worked, err)
	}
	if worked, err := s.deliverNextInvite(t.Context(), first, now); err != nil || worked {
		t.Fatalf("retry delay %v %v", worked, err)
	}
	var calls int
	var lock sync.Mutex
	var group sync.WaitGroup
	ok := mailFunc(func(ctx context.Context, to, subject, body string) error {
		lock.Lock()
		calls++
		lock.Unlock()
		return nil
	})
	for range 4 {
		group.Go(func() {
			if _, err := s.deliverNextInvite(t.Context(), ok, now.Add(2*time.Minute)); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	var state string
	var attempts int
	if err := s.DB.QueryRow("SELECT delivery_status,delivery_attempts FROM email_invitations WHERE id=$1", invitation.ID).Scan(&state, &attempts); err != nil || state != "sent" || attempts != 2 || calls != 1 {
		t.Fatalf("delivery state %q attempts=%d sends=%d: %v", state, attempts, calls, err)
	}
	if _, err := uuid.Parse(invitation.ID); err != nil {
		t.Fatal(err)
	}
}
