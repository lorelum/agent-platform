package agentrun

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/robfig/cron/v3"
)

const MaxWebhookBody = 256 << 10

var ErrWebhookSignature = errors.New("invalid webhook signature")
var eventToken = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)
var templateField = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*(\.[a-zA-Z_][a-zA-Z0-9_-]*)*$`)
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

type TriggerTarget struct {
	WorkerID       string `json:"workerId"`
	DefinitionID   string `json:"definitionId"`
	Enabled        bool   `json:"enabled"`
	RequiresResult bool   `json:"requiresResult"`
}

func (t TriggerTarget) validate() error {
	if !workerID.MatchString(t.WorkerID) || !definitionID.MatchString(t.DefinitionID) {
		return fmt.Errorf("invalid Worker or definition ID: %w", apperr.ErrInvalid)
	}
	return nil
}

type EventRule struct {
	ID string `json:"id,omitempty"`
	TriggerTarget
	Source        string `json:"source"`
	EventType     string `json:"eventType"`
	InputTemplate string `json:"inputTemplate"`
	SecretRef     string `json:"secretRef,omitempty"`
}

func WebhookSecretName(id string) string { return "ap-webhook-" + id }

type Schedule struct {
	ID string `json:"id,omitempty"`
	TriggerTarget
	Input    string     `json:"input"`
	Cron     string     `json:"cron"`
	Timezone string     `json:"timezone"`
	NextDue  *time.Time `json:"nextDue,omitempty"`
	Owner    string     `json:"-"`
	Version  int64      `json:"-"`
}

func (s Schedule) Parse() (cron.Schedule, error) {
	if len(s.Cron) > 256 || len(strings.Fields(s.Cron)) != 5 || strings.Contains(s.Cron, "=") ||
		len(s.Timezone) > 128 || s.Timezone == "" || s.Timezone == "Local" {
		return nil, fmt.Errorf("expected five-field cron and IANA timezone: %w", apperr.ErrInvalid)
	}
	if _, err := time.LoadLocation(s.Timezone); err != nil {
		return nil, fmt.Errorf("invalid IANA timezone: %w", apperr.ErrInvalid)
	}
	parsed, err := cronParser.Parse("CRON_TZ=" + s.Timezone + " " + strings.TrimSpace(s.Cron))
	if err != nil {
		return nil, fmt.Errorf("invalid five-field cron: %w", apperr.ErrInvalid)
	}
	return parsed, nil
}

type Trigger struct {
	ID             string     `json:"id"`
	RuleID         string     `json:"ruleId,omitempty"`
	ScheduleID     string     `json:"scheduleId,omitempty"`
	Source         string     `json:"source"`
	EventID        string     `json:"eventId,omitempty"`
	DefinitionID   string     `json:"definitionId"`
	WorkerID       string     `json:"workerId"`
	RequiresResult bool       `json:"requiresResult"`
	InputSHA256    string     `json:"inputSha256,omitempty"`
	RecordedAt     time.Time  `json:"recordedAt"`
	ScheduledAt    *time.Time `json:"scheduledAt,omitempty"`
	MissedUntil    *time.Time `json:"missedUntil,omitempty"`
	Timezone       string     `json:"timezone,omitempty"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	ConversationID string     `json:"conversationId,omitempty"`
	RunID          string     `json:"runId,omitempty"`
}

type TriggerPage struct {
	Triggers []Trigger `json:"triggers"`
	Next     int64     `json:"nextCursor,omitempty"`
}

type WebhookSecrets interface {
	WebhookSecret(context.Context, string, string) ([]byte, error)
}

// TriggerPolicyProbe checks the authorized current Worker after the intake transaction is closed.
type TriggerPolicyProbe func(context.Context, Scope) bool

type triggerStore interface {
	SaveEventRule(context.Context, string, string, EventRule) (EventRule, error)
	EventRule(context.Context, string) (string, EventRule, error)
	EventRules(context.Context, string) ([]EventRule, error)
	SaveSchedule(context.Context, string, string, Schedule) (Schedule, error)
	Schedule(context.Context, string, string) (Schedule, error)
	Schedules(context.Context, string) ([]Schedule, error)
	NextSchedules(context.Context) ([]Schedule, error)
	AcceptWebhook(context.Context, string, EventRule, string, string, []byte, bool, TriggerPolicyProbe) (Trigger, bool, error)
	AcceptSchedule(context.Context, Schedule, time.Time, *time.Time, time.Time, TriggerPolicyProbe) (bool, error)
	Triggers(context.Context, string, string, string, int64) (TriggerPage, error)
	RunTrigger(context.Context, string, string) (*Trigger, error)
}

func (s *Service) ConfigureWebhookSecrets(secrets WebhookSecrets) { s.secrets = secrets }

func (s *Service) SaveEventRule(ctx context.Context, owner, id string, r EventRule) (EventRule, error) {
	if id != "" && !wire.ValidID(id) {
		return EventRule{}, apperr.ErrNotFound
	}
	if err := r.validate(); err != nil {
		return EventRule{}, err
	}
	if !eventToken.MatchString(r.Source) || !eventToken.MatchString(r.EventType) || strings.TrimSpace(r.InputTemplate) == "" || len(r.InputTemplate) > MaxInput {
		return EventRule{}, fmt.Errorf("invalid event source, type, or input template: %w", apperr.ErrInvalid)
	}
	if _, err := renderTemplate(r.InputTemplate, nil); err != nil {
		return EventRule{}, err
	}
	return s.store.SaveEventRule(ctx, owner, id, r)
}

func (s *Service) EventRule(ctx context.Context, owner, id string) (EventRule, error) {
	actual, rule, err := s.store.EventRule(ctx, id)
	if err != nil {
		return rule, err
	}
	if owner != actual {
		return EventRule{}, apperr.ErrNotFound
	}
	return rule, nil
}

func (s *Service) EventRules(ctx context.Context, owner string) ([]EventRule, error) {
	return s.store.EventRules(ctx, owner)
}

// TriggerCompactionWithoutHistory records a legacy schedule that cannot start
// a new conversation.
const TriggerCompactionWithoutHistory = "compaction_requires_history"

func (s *Service) SaveSchedule(ctx context.Context, owner, id string, config Schedule) (Schedule, error) {
	if id != "" && !wire.ValidID(id) {
		return Schedule{}, apperr.ErrNotFound
	}
	if err := config.validate(); err != nil {
		return Schedule{}, err
	}
	if strings.TrimSpace(config.Input) == "" || len(config.Input) > MaxInput {
		return Schedule{}, fmt.Errorf("invalid schedule input: %w", apperr.ErrInvalid)
	}
	if config.Input == "/compact" {
		if id == "" || config.Enabled {
			return Schedule{}, fmt.Errorf("compaction requires a previous turn: %w", apperr.ErrInvalid)
		}
		existing, err := s.store.Schedule(ctx, owner, id)
		if err != nil {
			return Schedule{}, err
		}
		if existing.Input != config.Input {
			return Schedule{}, fmt.Errorf("compaction requires a previous turn: %w", apperr.ErrInvalid)
		}
	}
	plan, err := config.Parse()
	if err != nil {
		return Schedule{}, err
	}
	next := plan.Next(time.Now().UTC()).UTC()
	if next.IsZero() {
		return Schedule{}, fmt.Errorf("cron has no next occurrence: %w", apperr.ErrInvalid)
	}
	config.NextDue = nil
	if config.Enabled {
		config.NextDue = &next
	}
	result, err := s.store.SaveSchedule(ctx, owner, id, config)
	if err == nil {
		select {
		case s.scheduleWake <- struct{}{}:
		default:
		}
	}
	return result, err
}

func (s *Service) Schedule(ctx context.Context, owner, id string) (Schedule, error) {
	return s.store.Schedule(ctx, owner, id)
}

func (s *Service) Schedules(ctx context.Context, owner string) ([]Schedule, error) {
	return s.store.Schedules(ctx, owner)
}

func (s *Service) TriggerHistory(ctx context.Context, owner, ruleID, scheduleID string, before int64) (TriggerPage, error) {
	if before < 0 || (ruleID == "") == (scheduleID == "") ||
		(ruleID != "" && !wire.ValidID(ruleID)) || (scheduleID != "" && !wire.ValidID(scheduleID)) {
		return TriggerPage{}, apperr.ErrInvalid
	}
	return s.store.Triggers(ctx, owner, ruleID, scheduleID, before)
}

func (s *Service) DeliverWebhook(ctx context.Context, id, timestamp, eventID, signature string, body []byte) (Trigger, error) {
	if !wire.ValidID(id) || !eventToken.MatchString(eventID) || len(timestamp) > 12 || len(body) > MaxWebhookBody {
		return Trigger{}, ErrWebhookSignature
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	now := time.Now().Unix()
	if err != nil || strconv.FormatInt(seconds, 10) != timestamp || seconds < now-300 || seconds > now+300 {
		return Trigger{}, ErrWebhookSignature
	}
	provided, err := hex.DecodeString(signature)
	if err != nil || len(provided) != sha256.Size {
		return Trigger{}, ErrWebhookSignature
	}
	if s.secrets == nil {
		return Trigger{}, ErrUnavailable
	}
	owner, rule, err := s.store.EventRule(ctx, id)
	if errors.Is(err, apperr.ErrNotFound) {
		return Trigger{}, ErrWebhookSignature
	}
	if err != nil {
		return Trigger{}, err
	}
	key, err := s.secrets.WebhookSecret(ctx, owner, id)
	if err != nil {
		if errors.Is(err, apperr.ErrNotFound) {
			return Trigger{}, ErrWebhookSignature
		}
		return Trigger{}, ErrUnavailable
	}
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, "v1\n"+id+"\n"+timestamp+"\n"+eventID+"\n")
	_, _ = mac.Write(body)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return Trigger{}, ErrWebhookSignature
	}
	raw := sha256.Sum256(body)
	t, created, err := s.store.AcceptWebhook(ctx, owner, rule, eventID, hex.EncodeToString(raw[:]), body, s.Enabled(), s.probeTriggerPolicyOverrides)
	if err == nil && created && t.RunID != "" {
		s.notifyConversation()
		s.wakeDispatcher()
	}
	return t, err
}

func (s *Service) probeTriggerPolicyOverrides(ctx context.Context, scope Scope) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	caps, err := s.ConversationCapabilities(ctx, scope)
	return err == nil && caps.PolicyOverrides
}

// RenderEvent accepts only a JSON object with the configured type. Template
// lookups select scalars; inserted text is never reinterpreted as a template.
func RenderEvent(rule EventRule, body []byte) (string, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var payload map[string]any
	if err := d.Decode(&payload); err != nil || payload == nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return "", fmt.Errorf("invalid event JSON: %w", apperr.ErrInvalid)
	}
	if eventType, ok := payload["type"].(string); !ok || eventType != rule.EventType {
		return "", fmt.Errorf("event type does not match rule: %w", apperr.ErrInvalid)
	}
	text, err := renderTemplate(rule.InputTemplate, payload)
	if err == nil && strings.TrimSpace(text) == "" {
		err = fmt.Errorf("rendered Run input is empty: %w", apperr.ErrInvalid)
	}
	if err == nil && text == "/compact" {
		err = fmt.Errorf("compaction requires a previous turn: %w", apperr.ErrInvalid)
	}
	return text, err
}

func renderTemplate(template string, data map[string]any) (string, error) {
	var out strings.Builder
	for {
		plain, rest, lookup := strings.Cut(template, "{{")
		if strings.Contains(plain, "}}") || out.Len()+len(plain) > MaxInput {
			return "", fmt.Errorf("invalid or oversized rendered input: %w", apperr.ErrInvalid)
		}
		out.WriteString(plain)
		if !lookup {
			return out.String(), nil
		}
		field, next, closed := strings.Cut(rest, "}}")
		field = strings.TrimSpace(field)
		if !closed || !templateField.MatchString(field) {
			return "", fmt.Errorf("invalid event template lookup: %w", apperr.ErrInvalid)
		}
		if data != nil {
			var value any = data
			for part := range strings.SplitSeq(field, ".") {
				obj, ok := value.(map[string]any)
				if !ok {
					value = nil
					break
				}
				value = obj[part]
			}
			var text string
			switch v := value.(type) {
			case string:
				text = v
			case json.Number:
				text = v.String()
			case bool:
				text = strconv.FormatBool(v)
			default:
				return "", fmt.Errorf("event template field is missing or not scalar: %w", apperr.ErrInvalid)
			}
			if out.Len()+len(text) > MaxInput {
				return "", fmt.Errorf("rendered Run input exceeds byte limit: %w", apperr.ErrInvalid)
			}
			out.WriteString(text)
		}
		template = next
	}
}

// ServeSchedules uses a fixed startup boundary; only dates before that minute
// can become an offline range. Slow live scans preserve every due instant.
func (s *Service) ServeSchedules(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	started := time.Now().UTC().Truncate(time.Minute)
	for ctx.Err() == nil {
		delay, err := s.scanSchedules(ctx, started, time.Now().UTC())
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warn("Agent schedule scan failed", "err", err)
			}
			delay = 2 * time.Second
		}
		if delay == 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-s.scheduleWake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (s *Service) scanSchedules(ctx context.Context, started, now time.Time) (time.Duration, error) {
	const idle = 24 * time.Hour
	rows, err := s.store.NextSchedules(ctx)
	if err != nil || len(rows) == 0 {
		return idle, err
	}
	future := rows[0].NextDue.Sub(now)
	if future > 0 {
		return future, nil
	}
	var changed bool
	for _, cfg := range rows {
		due := *cfg.NextDue
		if due.After(now) {
			break
		}
		plan, err := cfg.Parse()
		if err != nil {
			return 0, err
		}
		var missedUntil *time.Time
		anchor := due
		if due.Before(started) {
			missedUntil = &started
			anchor = started.Add(-time.Second)
		}
		next := plan.Next(anchor).UTC()
		if changedRun, err := s.store.AcceptSchedule(ctx, cfg, due, missedUntil, next, s.probeTriggerPolicyOverrides); err != nil {
			return 0, err
		} else {
			changed = changed || changedRun
		}
	}
	if changed {
		s.notifyConversation()
		s.wakeDispatcher()
	}
	return 0, nil
}
