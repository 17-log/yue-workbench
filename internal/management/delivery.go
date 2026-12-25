package management

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/database"
	"github.com/17-log/yue-workbench/protocol"
	mail "github.com/wneessen/go-mail"
)

const deliverySchema = `
ALTER TABLE idempotency ADD COLUMN expires INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idempotency_expiry ON idempotency(expires);
ALTER TABLE email_invitations ADD COLUMN delivery_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE email_invitations ADD COLUMN delivery_lease INTEGER NOT NULL DEFAULT 0;
ALTER TABLE email_invitations ADD COLUMN delivery_owner TEXT NOT NULL DEFAULT '';
ALTER TABLE email_invitations ADD COLUMN delivery_next INTEGER NOT NULL DEFAULT 0;
CREATE INDEX email_invite_delivery_queue ON email_invitations(state,delivery_status,delivery_next);
`
const maxDeliveryAttempts = 6

type SMTPConfig struct {
	Host, From, User, Password string
	Port                       int
	ImplicitTLS                bool
}
type smtpSender struct {
	client *mail.Client
	from   string
}
type invitationSender interface {
	Send(context.Context, string, string, string) error
}

func openSMTP(cfg *SMTPConfig) (*smtpSender, error) {
	if cfg == nil {
		return nil, nil
	}
	from, ok := normalizedEmail(cfg.From)
	if !ok || cfg.Host == "" || strings.ContainsAny(cfg.Host, "\t\r\n /?#") || cfg.Port < 1 || cfg.Port > 65535 ||
		(cfg.User == "") != (cfg.Password == "") {
		return nil, errors.New("invalid SMTP invitation delivery configuration")
	}
	opts := []mail.Option{mail.WithPort(cfg.Port), mail.WithTimeout(15 * time.Second), mail.WithTLSPolicy(mail.TLSMandatory)}
	if cfg.ImplicitTLS {
		opts = append(opts, mail.WithSSL())
	}
	if cfg.User != "" {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthAutoDiscover), mail.WithUsername(cfg.User), mail.WithPassword(cfg.Password))
	}
	c, err := mail.NewClient(cfg.Host, opts...)
	if err != nil {
		return nil, errors.New("cannot initialize SMTP invitation sender")
	}
	return &smtpSender{client: c, from: from}, nil
}
func (s *smtpSender) Send(ctx context.Context, recipient, subject, body string) error {
	msg := mail.NewMsg()
	if err := msg.From(s.from); err != nil {
		return err
	}
	if err := msg.To(recipient); err != nil {
		return err
	}
	msg.Subject(subject)
	msg.SetBodyString(mail.TypeTextPlain, body)
	return s.client.DialAndSendWithContext(ctx, msg)
}

type deliveryJob struct {
	ID, Tenant, Member, Owner string
	Attempts                  int
}

func (s *Server) deliverNextInvite(ctx context.Context, sender invitationSender, now time.Time) (bool, error) {
	var job deliveryJob
	job.Owner = protocol.Token()
	// Claim and stamp in one SQL statement. A competing updater has to recheck
	// the lease predicate and cannot claim this invitation until the lease ends.
	err := s.DB.QueryRowContext(ctx, `UPDATE email_invitations
		SET delivery_owner=$1,delivery_lease=$2,delivery_attempts=delivery_attempts+1
		WHERE id=(SELECT v.id FROM email_invitations v JOIN tenants t ON t.id=v.tenant
			WHERE v.state='pending' AND v.delivery_status<>'sent' AND v.expires>$3 AND t.active=1
				AND v.delivery_attempts<$4 AND v.delivery_lease<=$3 AND v.delivery_next<=$3
			ORDER BY v.created,v.id LIMIT 1)
			AND state='pending' AND delivery_status<>'sent' AND delivery_lease<=$3
		RETURNING id,tenant,member,delivery_attempts`, job.Owner, now.Add(time.Minute).Unix(), now.Unix(), maxDeliveryAttempts).
		Scan(&job.ID, &job.Tenant, &job.Member, &job.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var recipient, tenantName string
	err = s.DB.QueryRowContext(ctx, `SELECT u.email,t.name FROM email_invitations v
		JOIN membership_identities i ON i.member=v.member AND i.tenant=v.tenant
		JOIN users u ON u.id=i.user_id JOIN tenants t ON t.id=v.tenant
		WHERE v.id=$1 AND v.delivery_owner=$2 AND v.state='pending' AND t.active=1 AND v.expires>$3`, job.ID, job.Owner, now.Unix()).Scan(&recipient, &tenantName)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	link := s.Config.PublicURL + "/#invite=" + s.invitationToken(job.ID)
	body := fmt.Sprintf("你受邀加入 %s 的 YUE 企业 AI 工作台。\n\n打开邀请链接：\n%s\n\n邀请从创建起七天内有效，只可接受一次。\n", tenantName, link)
	sendCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	sendErr := sender.Send(sendCtx, recipient, "YUE 企业 AI 工作台成员邀请", body)
	cancel()
	status := "sent"
	var next int64
	if sendErr != nil {
		status = "failed"
		next = now.Add(time.Minute << (job.Attempts - 1)).Unix()
	}
	// The result must not reference the transport error, recipient or link.
	updateCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	_, err = s.DB.ExecContext(updateCtx, `UPDATE email_invitations SET delivery_status=$1,delivery_next=$2,delivery_lease=0,delivery_owner=''
		WHERE id=$3 AND tenant=$4 AND delivery_owner=$5`, status, next, job.ID, job.Tenant, job.Owner)
	return true, err
}

func logRetentionDays() int {
	days, err := strconv.Atoi(strings.TrimSpace(os.Getenv("YUE_LOG_RETENTION_DAYS")))
	if err != nil || days < 0 || int64(days) > math.MaxInt64/86400 {
		return 180
	}
	return days
}

func (s *Server) pruneManagement(ctx context.Context, now int64) error {
	for _, stmt := range []string{
		"DELETE FROM idempotency WHERE expires>0 AND expires<=$1",
		"DELETE FROM member_import_previews WHERE expires<=$1",
		"DELETE FROM oidc_flows WHERE expires<=$1",
		"DELETE FROM oidc_tenant_choices WHERE expires<=$1",
		"DELETE FROM sessions WHERE expires<=$1",
		"DELETE FROM authorizations WHERE expires<=$1",
		"DELETE FROM artifact_tickets WHERE expires<=$1",
		"DELETE FROM skill_download_tickets WHERE expires<=$1",
		"DELETE FROM metering_nonces WHERE expires<=$1",
		"UPDATE tenant_exports SET payload=NULL WHERE expires<=$1 AND payload IS NOT NULL",
	} {
		if _, err := s.DB.ExecContext(ctx, stmt, now); err != nil {
			return err
		}
	}
	if days := logRetentionDays(); days > 0 {
		cutoff := now - int64(days)*86400
		for _, stmt := range []string{
			"DELETE FROM audit WHERE created<=$1",
			"DELETE FROM channel_events WHERE created<=$1",
			"DELETE FROM skill_activity WHERE occurred<=$1",
			"DELETE FROM notification_dispatches WHERE sent_at<=$1",
			"DELETE FROM usage_settlement_outbox WHERE state IN ('settled','released') AND created<=$1",
			`DELETE FROM task_events WHERE created<=$1 AND NOT EXISTS (
            SELECT 1 FROM tasks t WHERE t.id=task_events.task AND t.status IN ('queued','leased','running','waiting_user'))`,
		} {
			if _, err := s.DB.ExecContext(ctx, stmt, cutoff); err != nil {
				return err
			}
		}
	}
	if s.dialect == database.SQLite {
		for _, stmt := range []string{"PRAGMA wal_checkpoint(PASSIVE)", "PRAGMA optimize"} {
			if _, err := s.DB.ExecContext(ctx, stmt); err != nil && ctx.Err() == nil {
				slog.Warn("SQLite maintenance failed", "statement", stmt, "error", sanitizeErrorForLog(err))
			}
		}
	}
	return nil
}

// RunManagementMaintenance owns invitation retries and temporary portal data.
func (s *Server) RunManagementMaintenance(ctx context.Context) {
	nextPrune, nextSupportPrune := time.Time{}, time.Time{}
	for ctx.Err() == nil {
		now := time.Now()
		if now.After(nextPrune) {
			if err := s.pruneManagement(ctx, now.Unix()); err != nil && ctx.Err() == nil {
				slog.Warn("management cleanup failed")
			}
			nextPrune = now.Add(time.Hour)
		}
		if now.After(nextSupportPrune) {
			if err := s.pruneSupport(ctx, now.Unix()); err != nil && ctx.Err() == nil {
				slog.Warn("support package cleanup failed")
			}
			nextSupportPrune = now.Add(time.Minute)
		}
		wait := time.Minute
		if s.smtp != nil {
			worked, err := s.deliverNextInvite(ctx, s.smtp, now)
			if err != nil && ctx.Err() == nil {
				slog.Warn("invitation delivery queue unavailable")
			}
			if worked && err == nil {
				continue
			}
			wait = 5 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}
