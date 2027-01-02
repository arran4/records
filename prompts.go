package records

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"text/template"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
)

const maxPromptRenderBytes = 16 << 10

var errPromptRenderLimit = errors.New("prompt render limit exceeded")

// promptOutput stops template execution before accumulating more than the
// documented limit, including whitespace and multiple small writes.
type promptOutput struct {
	buffer bytes.Buffer
}

func (p *promptOutput) Write(b []byte) (int, error) {
	if len(b) > maxPromptRenderBytes-p.buffer.Len() {
		return 0, errPromptRenderLimit
	}
	return p.buffer.Write(b)
}

// PromptTemplate is a user-managed reusable AI prompt action rendered with Go text/template (#132).
type PromptTemplate struct {
	ID             string `json:"id"`
	OwnerAccountID string `json:"owner_account_id"`
	Name           string `json:"name"`
	Description    string `json:"description,omitempty"`
	BodyTemplate   string `json:"body_template"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// UpsertPromptTemplateInput creates or updates a custom prompt action template.
type UpsertPromptTemplateInput struct {
	ID           string `json:"id,omitempty"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	BodyTemplate string `json:"body_template"`
}

// PromptContext is the bounded, secret-free typed data model exposed to prompt templates (#132).
type PromptContext struct {
	RecordID        string
	RecordURL       string
	Title           string
	VendorName      string
	VendorLocation  string
	RecordDate      string
	Currency        string
	TotalDisplay    string
	ApprovalState   string
	LifecycleStage  string
	SystemLabels    []string
	UserLabels      []string
	Discrepancies   []string
	OpenQuestions   []string
	ApplicableGuide string
}

// PromptAction is a rendered contextual AI prompt action (built-in or custom).
type PromptAction struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Text        string `json:"text,omitempty"`
	Primary     bool   `json:"primary,omitempty"`
	IsCustom    bool   `json:"is_custom,omitempty"`
	RenderError string `json:"render_error,omitempty"`
}

var promptFuncMap = template.FuncMap{
	"join":  strings.Join,
	"upper": strings.ToUpper,
	"lower": strings.ToLower,
	"trim":  strings.TrimSpace,
}

// RenderPromptTemplate executes tmplText against the bounded PromptContext using
// only allowlisted helper functions and a 16 KiB output limit.
func RenderPromptTemplate(tmplText string, pctx PromptContext) (string, error) {
	t, err := template.New("prompt").Funcs(promptFuncMap).Option("missingkey=zero").Parse(tmplText)
	if err != nil {
		return "", fmt.Errorf("invalid template syntax: %w", err)
	}
	var out promptOutput
	if err := t.Execute(&out, pctx); err != nil {
		if errors.Is(err, errPromptRenderLimit) {
			return "", domain.ValidationError("prompt_too_large", fmt.Sprintf("rendered prompt exceeds %d bytes", maxPromptRenderBytes), nil)
		}
		return "", fmt.Errorf("template render error: %w", err)
	}
	return strings.TrimSpace(out.buffer.String()), nil
}

// BuildPromptContext constructs a secret-free PromptContext from a visible record.
func BuildPromptContext(c *domain.Case, applicableGuide string) PromptContext {
	if c == nil {
		return PromptContext{}
	}
	cur := strings.TrimSpace(c.Facts.Currency)
	totalDisp := ""
	if c.Facts.TotalMinor != nil && cur != "" {
		totalDisp = cur + " " + money.FormatMinor(*c.Facts.TotalMinor, cur)
	}
	var discs []string
	for _, d := range c.Validation.Discrepancies {
		if d.Message != "" {
			discs = append(discs, d.Message)
		} else if d.Code != "" {
			discs = append(discs, d.Code)
		}
	}
	return PromptContext{
		RecordID:        c.ID,
		RecordURL:       "/records/" + c.ID,
		Title:           strings.TrimSpace(c.Facts.Title),
		VendorName:      strings.TrimSpace(c.Facts.VendorName),
		VendorLocation:  strings.TrimSpace(c.Facts.VendorLocationName),
		RecordDate:      strings.TrimSpace(c.Facts.RecordDate),
		Currency:        cur,
		TotalDisplay:    totalDisp,
		ApprovalState:   string(c.ApprovalState),
		LifecycleStage:  c.LifecycleStage,
		SystemLabels:    append([]string(nil), c.SystemLabels...),
		UserLabels:      append([]string(nil), c.Facts.Labels...),
		Discrepancies:   discs,
		OpenQuestions:   append([]string(nil), c.Questions...),
		ApplicableGuide: strings.TrimSpace(applicableGuide),
	}
}

// CanOfferAIPrompt preserves the queue and detail copy-prompt privacy boundary.
func CanOfferAIPrompt(c *domain.Case) bool {
	return c != nil && c.ProcessingMode != domain.ModeHumanOnly &&
		c.ApprovalState != domain.StateArchived &&
		(c.ProcessingMode != domain.ModeHumanFirst || c.AIReleased)
}

// BuildContextualPromptActions returns built-in state-driven actions plus
// rendered custom templates, only when copy-prompt actions are permitted (#132).
func BuildContextualPromptActions(c *domain.Case, applicableGuide string, custom []PromptTemplate) []PromptAction {
	if !CanOfferAIPrompt(c) {
		return nil
	}
	pctx := BuildPromptContext(c, applicableGuide)
	primaryID := "re_evaluate"
	switch {
	case c.OpenInfoRequestCount > 0 || len(c.Questions) > 0:
		primaryID = "answer_questions"
	case len(c.Validation.Discrepancies) > 0:
		primaryID = "verify_discrepancies"
	case c.LifecycleStage == domain.LifecycleAwaitingPopulation || c.LifecycleStage == domain.LifecycleAIQueued || c.LifecycleStage == domain.LifecycleProcessing:
		primaryID = "evaluate"
	}

	builtIns := []struct {
		id, label, desc, body string
	}{
		{
			id:    "evaluate",
			label: "Evaluate & itemise",
			desc:  "Initial extraction, classification, metadata, and line-item proposal.",
			body:  "Please process Records record {{.RecordID}} ({{.RecordURL}}).\nCall records_prepare_record_processing(record_id=\"{{.RecordID}}\"), inspect all attached evidence with records_read_attachment, apply the user's processing guide, choose a short memorable content-based title (do not repeat merchant/branch/date unless a contextual note requests it), extract merchant, date, totals, labels, metadata, and all legible line items in integer minor units, and submit a pending_review proposal with records_submit_proposal (do not approve or invent missing facts).",
		},
		{
			id:    "re_evaluate",
			label: "Re-evaluate record",
			desc:  "Re-read evidence, latest comments, and processing guides to propose updates.",
			body:  "Please re-evaluate Records record {{.RecordID}} ({{.RecordURL}}).\nCall records_prepare_record_processing(record_id=\"{{.RecordID}}\"), review the latest comments, processing guide, and attachments, preserve valid human edits, and submit an updated proposal with records_submit_proposal.",
		},
		{
			id:    "verify_discrepancies",
			label: "Verify discrepancies",
			desc:  "Focus on resolving financial or validation discrepancies against original evidence.",
			body:  "Please verify validation discrepancies on Records record {{.RecordID}} ({{.RecordURL}}).\n{{if .Discrepancies}}Reported discrepancies:\n{{range .Discrepancies}}- {{.}}\n{{end}}{{end}}Call records_prepare_record_processing(record_id=\"{{.RecordID}}\"), compare totals, tax, discounts, and line items against the original attachment, and submit a corrected proposal or explain any genuine mismatch.",
		},
		{
			id:    "answer_questions",
			label: "Answer open questions",
			desc:  "Inspect open information requests and update facts or follow-up questions.",
			body:  "Please review open questions and information requests on Records record {{.RecordID}} ({{.RecordURL}}).\n{{if .OpenQuestions}}Open questions:\n{{range .OpenQuestions}}- {{.}}\n{{end}}{{end}}Call records_prepare_record_processing(record_id=\"{{.RecordID}}\"), check comments and attachments, and submit a proposal addressing what the evidence supports.",
		},
	}

	actions := make([]PromptAction, 0, len(builtIns)+len(custom))
	for _, b := range builtIns {
		if b.id == primaryID {
			txt, err := RenderPromptTemplate(b.body, pctx)
			act := PromptAction{ID: b.id, Label: b.label, Description: b.desc, Text: txt, Primary: true}
			if err != nil {
				act.RenderError = err.Error()
			}
			actions = append(actions, act)
			break
		}
	}
	for _, b := range builtIns {
		if b.id == primaryID {
			continue
		}
		txt, err := RenderPromptTemplate(b.body, pctx)
		act := PromptAction{ID: b.id, Label: b.label, Description: b.desc, Text: txt}
		if err != nil {
			act.RenderError = err.Error()
		}
		actions = append(actions, act)
	}
	for _, tpl := range custom {
		txt, err := RenderPromptTemplate(tpl.BodyTemplate, pctx)
		act := PromptAction{
			ID:          "custom:" + tpl.ID,
			Label:       tpl.Name,
			Description: tpl.Description,
			Text:        txt,
			IsCustom:    true,
		}
		if err != nil {
			act.RenderError = err.Error()
		}
		actions = append(actions, act)
	}
	return actions
}

func (s *Records) ListPromptTemplates(ctx context.Context, actor *domain.Actor) ([]PromptTemplate, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	rows, err := s.q.ListPromptTemplatesByOwner(ctx, actor.AccountID)
	if err != nil {
		return nil, err
	}
	out := make([]PromptTemplate, 0, len(rows))
	for _, r := range rows {
		out = append(out, PromptTemplate{
			ID:             r.ID,
			OwnerAccountID: r.OwnerAccountID,
			Name:           r.Name,
			Description:    r.Description,
			BodyTemplate:   r.BodyTemplate,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Records) UpsertPromptTemplate(ctx context.Context, actor *domain.Actor, in UpsertPromptTemplateInput) (*PromptTemplate, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Description = strings.TrimSpace(in.Description)
	in.BodyTemplate = strings.TrimSpace(in.BodyTemplate)
	if in.Name == "" || in.BodyTemplate == "" {
		return nil, domain.ValidationError("invalid_prompt_template", "name and body_template are required", nil)
	}
	// Validate syntax against a bounded sample context before saving.
	sample := PromptContext{
		RecordID:       "00000000-0000-0000-0000-000000000000",
		RecordURL:      "/records/00000000-0000-0000-0000-000000000000",
		Title:          "Sample receipt",
		VendorName:     "Sample Vendor",
		RecordDate:     "2026-12-24",
		Currency:       "AUD",
		TotalDisplay:   "AUD 30.00",
		ApprovalState:  "pending_review",
		LifecycleStage: "ready_for_review",
		SystemLabels:   []string{"sys:human-review"},
		UserLabels:     []string{"groceries"},
	}
	if _, err := RenderPromptTemplate(in.BodyTemplate, sample); err != nil {
		return nil, domain.ValidationError("invalid_prompt_template", err.Error(), nil)
	}

	now := nowUTC()
	if strings.TrimSpace(in.ID) != "" {
		existing, err := s.q.GetPromptTemplateByIDAndOwner(ctx, sqlc.GetPromptTemplateByIDAndOwnerParams{
			ID:             in.ID,
			OwnerAccountID: actor.AccountID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("prompt template not found")
		}
		if err != nil {
			return nil, err
		}
		if err := s.q.UpdatePromptTemplate(ctx, sqlc.UpdatePromptTemplateParams{
			Name:           in.Name,
			Description:    in.Description,
			BodyTemplate:   in.BodyTemplate,
			UpdatedAt:      now,
			ID:             existing.ID,
			OwnerAccountID: actor.AccountID,
		}); err != nil {
			return nil, err
		}
		return &PromptTemplate{
			ID:             existing.ID,
			OwnerAccountID: actor.AccountID,
			Name:           in.Name,
			Description:    in.Description,
			BodyTemplate:   in.BodyTemplate,
			CreatedAt:      existing.CreatedAt,
			UpdatedAt:      now,
		}, nil
	}
	tid := id.New()
	if err := s.q.InsertPromptTemplate(ctx, sqlc.InsertPromptTemplateParams{
		ID:             tid,
		OwnerAccountID: actor.AccountID,
		Name:           in.Name,
		Description:    in.Description,
		BodyTemplate:   in.BodyTemplate,
		CreatedAt:      now,
		UpdatedAt:      now,
	}); err != nil {
		return nil, err
	}
	return &PromptTemplate{
		ID:             tid,
		OwnerAccountID: actor.AccountID,
		Name:           in.Name,
		Description:    in.Description,
		BodyTemplate:   in.BodyTemplate,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (s *Records) DeletePromptTemplate(ctx context.Context, actor *domain.Actor, templateID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	n, err := s.q.DeletePromptTemplateByID(ctx, sqlc.DeletePromptTemplateByIDParams{
		ID:             strings.TrimSpace(templateID),
		OwnerAccountID: actor.AccountID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.NotFoundError("prompt template not found")
	}
	return nil
}
