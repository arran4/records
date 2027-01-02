package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/money"
)

func (h *appHandler) checkCSRF(w http.ResponseWriter, r *http.Request, sess *domain.Session) bool {
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return false
	}
	return true
}

func toAssetRows(items []domain.Asset) []AssetRowView {
	out := make([]AssetRowView, 0, len(items))
	for _, a := range items {
		recURL := ""
		if a.CaseID != "" {
			recURL = "/records/" + url.PathEscape(a.CaseID)
		}
		out = append(out, AssetRowView{
			ID:               a.ID,
			Name:             a.Name,
			Quantity:         a.Quantity,
			ScopeDisplayName: a.ScopeDisplayName,
			OwnerLabel:       a.Owner.Label,
			VendorName:       a.VendorName,
			Model:            a.Model,
			Serial:           a.Serial,
			PurchaseDate:     a.PurchaseDate,
			WarrantyUntil:    a.WarrantyUntil,
			WarrantyDuration: a.WarrantyDuration,
			RecordURL:        recURL,
		})
	}
	return out
}

func formatBoundarySummary(mode string, allowedGroupIDs []string, allowUncat bool, groupNames map[string]string) string {
	if mode == domain.GroupAccessAll && allowUncat {
		return "All my groups, contacts and merchants (incl. private)"
	}
	gPart := "All accessible groups"
	if mode == domain.GroupAccessNone {
		gPart = "No groups"
	} else if len(allowedGroupIDs) > 0 {
		names := make([]string, 0, len(allowedGroupIDs))
		for _, id := range allowedGroupIDs {
			if n, ok := groupNames[id]; ok {
				names = append(names, n)
			} else {
				names = append(names, id)
			}
		}
		gPart = strings.Join(names, ", ")
	}
	uPart := "No Uncategorized"
	if allowUncat {
		uPart = "Uncategorized allowed"
	}
	return gPart + " / " + uPart
}

func (h *appHandler) buildPartyOptionsForActor(r *http.Request, actor *domain.Actor) []PartyOptionView {
	out := []PartyOptionView{{
		Key:   string(domain.PartyMember) + ":" + actor.AccountID,
		Kind:  string(domain.PartyMember),
		ID:    actor.AccountID,
		Label: actor.DisplayName + " (You)",
	}}
	seen := map[string]bool{out[0].Key: true}
	seenMembers := map[string]bool{actor.AccountID: true}
	if ctxPayload, err := h.svc.GetContext(r.Context(), actor, "", ""); err == nil && ctxPayload != nil {
		for _, g := range ctxPayload.Groups {
			for _, m := range g.Members {
				k := string(m.PartyKind) + ":" + m.PartyID
				if seen[k] {
					continue
				}
				seen[k] = true
				if m.PartyKind == domain.PartyMember {
					seenMembers[m.PartyID] = true
				}
				out = append(out, PartyOptionView{Key: k, Kind: string(m.PartyKind), ID: m.PartyID, Label: m.DisplayName})
			}
		}
		for _, ct := range ctxPayload.Contacts {
			// Deduplicate contacts linked to an already-listed real account (#125).
			if ct.LinkedAccountID != "" && seenMembers[ct.LinkedAccountID] {
				continue
			}
			k := string(domain.PartyContact) + ":" + ct.ID
			if seen[k] {
				continue
			}
			seen[k] = true
			suffix := " (Contact)"
			if ct.Status == "provisional" {
				suffix = " (Provisional contact)"
			}
			out = append(out, PartyOptionView{Key: k, Kind: string(domain.PartyContact), ID: ct.ID, Label: ct.DisplayName + suffix})
		}
	}
	return out
}

// --- Inventory ---

func (h *appHandler) handleInventoryGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	warranty := r.URL.Query().Get("warranty") == "true"
	items, err := h.svc.ListAssets(r.Context(), actor, records.ListAssetsFilter{
		View:           "all",
		Query:          query,
		WarrantyActive: warranty,
	})
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Failed to load inventory", err.Error())
		return
	}
	data := h.basePageData(r, actor, sess, "Inventory", "inventory", 0)
	data.Inventory = &InventoryView{
		Query:          query,
		WarrantyActive: warranty,
		Assets:         toAssetRows(items),
		Groups:         data.Groups,
		PartyOptions:   h.buildPartyOptionsForActor(r, actor),
		Notice:         strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:          strings.TrimSpace(r.URL.Query().Get("error")),
	}
	h.render(w, r, http.StatusOK, "inventory", data)
}

func (h *appHandler) handleInventoryPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	scope, err := parseScopeValue(r.FormValue("scope"))
	if err != nil {
		http.Redirect(w, r, "/inventory?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	owner := parsePartyKey(r.FormValue("owner"))
	if owner.Kind == "" {
		owner = domain.PartyRef{Kind: domain.PartyMember, ID: actor.AccountID}
	}
	if _, err := h.svc.CreateAsset(r.Context(), actor, records.CreateAssetInput{
		Scope:         scope,
		Owner:         owner,
		Name:          strings.TrimSpace(r.FormValue("name")),
		Quantity:      strings.TrimSpace(r.FormValue("quantity")),
		Model:         strings.TrimSpace(r.FormValue("model")),
		Serial:        strings.TrimSpace(r.FormValue("serial")),
		VendorName:    strings.TrimSpace(r.FormValue("vendor_name")),
		PurchaseDate:  strings.TrimSpace(r.FormValue("purchase_date")),
		WarrantyUntil: strings.TrimSpace(r.FormValue("warranty_until")),
		WarrantyNotes: strings.TrimSpace(r.FormValue("warranty_notes")),
	}); err != nil {
		http.Redirect(w, r, "/inventory?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/inventory?notice="+url.QueryEscape("Asset added"), http.StatusSeeOther)
}

// --- Groups & Ledger ---

func buildGroupSubTabs(gid, activeTab string) []TabItem {
	base := "/groups/" + url.PathEscape(gid)
	return []TabItem{
		{Label: "Inbox", URL: base, Active: activeTab == "inbox"},
		{Label: "Records", URL: base + "/records", Active: activeTab == "records"},
		{Label: "Inventory", URL: base + "/inventory", Active: activeTab == "inventory"},
		{Label: "Rules & notes", URL: base + "/rules", Active: activeTab == "rules"},
		{Label: "Ledger", URL: base + "/ledger", Active: activeTab == "ledger"},
	}
}

func (h *appHandler) handleGroupGet(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("id")
	legacyTab := strings.TrimSpace(r.URL.Query().Get("tab"))
	switch legacyTab {
	case "records", "inventory", "rules", "ledger":
		q := r.URL.Query()
		q.Del("tab")
		target := "/groups/" + url.PathEscape(gid) + "/" + legacyTab
		if enc := q.Encode(); enc != "" {
			target += "?" + enc
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	h.renderGroupTab(w, r, "inbox")
}

func (h *appHandler) handleGroupRecordsGet(w http.ResponseWriter, r *http.Request) {
	h.renderGroupTab(w, r, "records")
}

func (h *appHandler) handleGroupInventoryGet(w http.ResponseWriter, r *http.Request) {
	h.renderGroupTab(w, r, "inventory")
}

func (h *appHandler) handleGroupRulesGet(w http.ResponseWriter, r *http.Request) {
	h.renderGroupTab(w, r, "rules")
}

func (h *appHandler) renderGroupTab(w http.ResponseWriter, r *http.Request, tab string) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	gid := r.PathValue("id")
	g, err := h.svc.GetGroup(r.Context(), actor, gid)
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Group unavailable", err.Error())
		return
	}
	queue := strings.TrimSpace(r.URL.Query().Get("queue"))
	if queue == "" {
		queue = "all_active"
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	gv := &GroupView{
		ID:              g.ID,
		DisplayName:     g.DisplayName,
		DefaultCurrency: g.DefaultCurrency,
		IsPersonal:      g.IsPersonal,
		SubTab:          tab,
		ActiveQueue:     queue,
		Query:           query,
		SubTabs:         buildGroupSubTabs(gid, tab),
		Notice:          strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:           strings.TrimSpace(r.URL.Query().Get("error")),
	}
	for _, m := range g.Members {
		gv.Members = append(gv.Members, GroupMemberView{DisplayName: m.DisplayName, PartyKind: string(m.PartyKind), Role: m.Role})
	}
	if contacts, err := h.svc.ListContacts(r.Context(), actor); err == nil {
		for _, ct := range contacts {
			gv.Contacts = append(gv.Contacts, ContactRowView{ID: ct.ID, DisplayName: ct.DisplayName, Email: ct.Email})
		}
	}
	switch tab {
	case "inbox", "records":
		filter := records.ListCasesFilter{View: "group", GroupID: gid, Query: query, Limit: 50}
		if tab == "inbox" {
			filter.Queue = queue
		} else {
			filter.ApprovalState = "filed"
		}
		if res, err := h.svc.ListCases(r.Context(), actor, filter); err == nil && res != nil {
			gv.Rows = toRecordRows(res.Items)
			qBase := "/groups/" + url.PathEscape(gid)
			if tab == "records" {
				qBase += "/records"
			}
			gv.QueueTabs = buildQueueTabs(qBase, nil, queue, res.Counts)
		}
	case "inventory":
		if items, err := h.svc.ListAssets(r.Context(), actor, records.ListAssetsFilter{View: "group", GroupID: gid}); err == nil {
			gv.Assets = toAssetRows(items)
		}
	case "rules":
		gv.Guide = h.buildGuideEditorView(
			r, actor, sess, "group", gid,
			g.DisplayName+" processing guide",
			"Shared living guidance for records in this group (applies to group members and authorized agents).",
			"/groups/"+url.PathEscape(gid)+"/rules",
		)
		if ctxPayload, err := h.svc.GetContext(r.Context(), actor, gid, ""); err == nil && ctxPayload != nil {
			activeGuideID := ""
			if gv.Guide != nil {
				activeGuideID = gv.Guide.NoteID
			}
			for _, n := range ctxPayload.Notes {
				if n.GroupID != nil && *n.GroupID == gid {
					if (activeGuideID != "" && n.ID == activeGuideID) || (n.ContextKind == "group" && strings.TrimSpace(n.Title) == "") {
						continue
					}
					gv.Notes = append(gv.Notes, NoteRuleView{ID: n.ID, Title: n.Title, Body: n.Body})
				}
			}
			for _, rl := range ctxPayload.Rules {
				if rl.GroupID != nil && *rl.GroupID == gid {
					gv.Rules = append(gv.Rules, NoteRuleView{ID: rl.ID, Title: rl.Title, Body: rl.Body, Enabled: rl.Enabled})
				}
			}
		}
	}
	data := h.basePageData(r, actor, sess, g.DisplayName, "group:"+g.ID, 0)
	for i := range data.Groups {
		if data.Groups[i].ID == g.ID {
			data.Groups[i].Active = true
		}
	}
	data.Group = gv
	h.render(w, r, http.StatusOK, "group", data)
}

func (h *appHandler) handleGroupAddMemberPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	gid := r.PathValue("id")
	cid := strings.TrimSpace(r.FormValue("contact_id"))
	if _, err := h.svc.AddGroupMember(r.Context(), actor, gid, records.GroupMemberInput{
		PartyKind: domain.PartyContact,
		PartyID:   cid,
	}); err != nil {
		http.Redirect(w, r, "/groups/"+url.PathEscape(gid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/groups/"+url.PathEscape(gid)+"?notice="+url.QueryEscape("Member added"), http.StatusSeeOther)
}

func (h *appHandler) handleLedgerGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	gid := r.PathValue("id")
	l, err := h.svc.GetGroupLedger(r.Context(), actor, gid)
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Ledger unavailable", err.Error())
		return
	}
	defCur := "AUD"
	memberCount := 0
	if g, gErr := h.svc.GetGroup(r.Context(), actor, gid); gErr == nil {
		if g.DefaultCurrency != "" {
			defCur = g.DefaultCurrency
		}
		memberCount = len(g.Members)
	}
	lv := &LedgerView{
		GroupID:          l.GroupID,
		GroupDisplayName: l.GroupDisplayName,
		DefaultCurrency:  defCur,
		MemberCount:      memberCount,
		SubTabs:          buildGroupSubTabs(gid, "ledger"),
		Note:             l.Note,
		PartyOptions:     h.buildPartyOptionsForActor(r, actor),
		Notice:           strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:            strings.TrimSpace(r.URL.Query().Get("error")),
	}
	for _, b := range l.Balances {
		netClass := ""
		if b.NetMinor > 0 {
			netClass = "positive"
		} else if b.NetMinor < 0 {
			netClass = "negative"
		}
		lv.Balances = append(lv.Balances, BalanceRowView{
			PartyLabel:  b.Party.Label,
			Currency:    b.Currency,
			Contributed: b.Currency + " " + money.FormatMinor(b.ContributedMinor, b.Currency),
			Allocated:   b.Currency + " " + money.FormatMinor(b.AllocatedMinor, b.Currency),
			RepaidOut:   b.Currency + " " + money.FormatMinor(b.RepaidOutMinor, b.Currency),
			RepaidIn:    b.Currency + " " + money.FormatMinor(b.RepaidInMinor, b.Currency),
			Net:         b.Currency + " " + money.FormatMinor(b.NetMinor, b.Currency),
			NetClass:    netClass,
		})
	}
	for _, p := range l.PairwiseSummaries {
		lv.PairwiseSummaries = append(lv.PairwiseSummaries, PairwiseRowView{
			Debtor:   p.Debtor.Label,
			Creditor: p.Creditor.Label,
			Amount:   p.Currency + " " + money.FormatMinor(p.AmountMinor, p.Currency),
		})
	}
	for _, u := range l.UnresolvedCases {
		tot := "—"
		if u.TotalMinor != nil {
			tot = u.Currency + " " + money.FormatMinor(*u.TotalMinor, u.Currency)
		}
		lv.Unresolved = append(lv.Unresolved, UnresolvedLedgerRow{
			RecordURL:  "/records/" + url.PathEscape(u.CaseID),
			VendorName: u.VendorName,
			RecordDate: u.RecordDate,
			Total:      tot,
		})
	}
	for _, rep := range l.Repayments {
		lv.Repayments = append(lv.Repayments, RepaymentRowView{
			From:      rep.From.Label,
			To:        rep.To.Label,
			Amount:    rep.Currency + " " + money.FormatMinor(rep.AmountMinor, rep.Currency),
			RepaidAt:  rep.RepaidAt,
			Reference: rep.Reference,
			Note:      rep.Note,
		})
	}
	data := h.basePageData(r, actor, sess, l.GroupDisplayName+" — Ledger", "group:"+gid, 0)
	data.Ledger = lv
	h.render(w, r, http.StatusOK, "ledger", data)
}

func (h *appHandler) handleRepaymentPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	gid := r.PathValue("id")
	cur := strings.ToUpper(strings.TrimSpace(r.FormValue("currency")))
	if cur == "" {
		cur = "AUD"
	}
	amtMinor, err := money.ParseMajorToMinor(r.FormValue("amount"), cur)
	if err != nil {
		http.Redirect(w, r, "/groups/"+url.PathEscape(gid)+"/ledger?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := h.svc.RecordRepayment(r.Context(), actor, gid, records.RecordRepaymentInput{
		From:        parsePartyKey(r.FormValue("from")),
		To:          parsePartyKey(r.FormValue("to")),
		Currency:    cur,
		AmountMinor: amtMinor,
		RepaidAt:    strings.TrimSpace(r.FormValue("repaid_at")),
		Note:        strings.TrimSpace(r.FormValue("note")),
	}); err != nil {
		http.Redirect(w, r, "/groups/"+url.PathEscape(gid)+"/ledger?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/groups/"+url.PathEscape(gid)+"/ledger?notice="+url.QueryEscape("Repayment recorded"), http.StatusSeeOther)
}

// --- Contacts ---

func (h *appHandler) handleContactsGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	contacts, err := h.svc.ListContacts(r.Context(), actor)
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Failed to load contacts", err.Error())
		return
	}
	rows := make([]ContactRowView, 0, len(contacts))
	var activeRows []ContactRowView
	for _, ct := range contacts {
		st := ct.Status
		if st == "" {
			st = "active"
		}
		row := ContactRowView{
			ID:              ct.ID,
			DisplayName:     ct.DisplayName,
			Email:           ct.Email,
			Phone:           ct.Phone,
			Notes:           ct.Notes,
			Status:          st,
			Linked:          ct.LinkedAccountID != "",
			LinkedAccountID: ct.LinkedAccountID,
			SourceCaseIDs:   ct.SourceCaseIDs,
			CanDelete:       ct.CanDelete,
		}
		rows = append(rows, row)
		if st == "active" {
			activeRows = append(activeRows, row)
		}
	}
	data := h.basePageData(r, actor, sess, "Contacts", "contacts", 0)
	data.Contacts = &ContactsView{
		Contacts:       rows,
		ActiveContacts: activeRows,
		Notice:         strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:          strings.TrimSpace(r.URL.Query().Get("error")),
	}
	h.render(w, r, http.StatusOK, "contacts", data)
}

func (h *appHandler) handleContactsPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if _, err := h.svc.CreateContact(r.Context(), actor, records.CreateContactInput{
		DisplayName: r.FormValue("display_name"),
		Email:       r.FormValue("email"),
		Phone:       r.FormValue("phone"),
		Notes:       r.FormValue("notes"),
	}); err != nil {
		http.Redirect(w, r, "/contacts?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/contacts?notice="+url.QueryEscape("Contact created"), http.StatusSeeOther)
}

func (h *appHandler) handleContactMatchPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	targetID := strings.TrimSpace(r.FormValue("target_contact_id"))
	if _, err := h.svc.MatchProvisionalContact(r.Context(), actor, r.PathValue("id"), targetID); err != nil {
		http.Redirect(w, r, "/contacts?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/contacts?notice="+url.QueryEscape("Provisional contact matched to existing contact"), http.StatusSeeOther)
}

func (h *appHandler) handleContactPromotePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if _, err := h.svc.PromoteProvisionalContact(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, "/contacts?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/contacts?notice="+url.QueryEscape("Contact promoted"), http.StatusSeeOther)
}

func (h *appHandler) handleContactLinkPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	acctID := strings.TrimSpace(r.FormValue("linked_account_id"))
	if _, err := h.svc.LinkContactToAccount(r.Context(), actor, r.PathValue("id"), acctID); err != nil {
		http.Redirect(w, r, "/contacts?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := "Contact linked to account"
	if acctID == "" {
		msg = "Contact unlinked"
	}
	http.Redirect(w, r, "/contacts?notice="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *appHandler) handleContactDeletePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if err := h.svc.DeleteProvisionalContact(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, "/contacts?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/contacts?notice="+url.QueryEscape("Provisional contact deleted"), http.StatusSeeOther)
}

// --- Merchants ---

func (h *appHandler) handleMerchantsGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	vendors, err := h.svc.ListVendors(r.Context(), actor, query, "")
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Failed to load merchants", err.Error())
		return
	}
	rows := make([]MerchantRowView, 0, len(vendors))
	for _, v := range vendors {
		st := v.Status
		if st == "" {
			st = "active"
		}
		rows = append(rows, MerchantRowView{
			ID:            v.ID,
			CanonicalName: v.CanonicalName,
			Aliases:       strings.Join(v.Aliases, ", "),
			Status:        st,
			SourceCaseIDs: v.SourceCaseIDs,
			CanDelete:     v.CanDelete,
			LocationCount: len(v.Locations),
			URL:           "/merchants/" + url.PathEscape(v.ID),
		})
	}
	data := h.basePageData(r, actor, sess, "Merchants", "merchants", 0)
	data.Merchants = &MerchantsView{
		Query:     query,
		Merchants: rows,
		Notice:    strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:     strings.TrimSpace(r.URL.Query().Get("error")),
	}
	h.render(w, r, http.StatusOK, "merchants", data)
}

func (h *appHandler) handleMerchantsPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	var aliases []string
	for _, a := range strings.Split(r.FormValue("aliases"), ",") {
		if t := strings.TrimSpace(a); t != "" {
			aliases = append(aliases, t)
		}
	}
	v, err := h.svc.CreateVendor(r.Context(), actor, records.CreateVendorInput{
		CanonicalName: r.FormValue("canonical_name"),
		Aliases:       aliases,
	})
	if err != nil {
		http.Redirect(w, r, "/merchants?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/merchants/"+url.PathEscape(v.ID)+"?notice="+url.QueryEscape("Merchant created"), http.StatusSeeOther)
}

func (h *appHandler) handleMerchantDetailGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	vid := r.PathValue("id")
	vendors, err := h.svc.ListVendors(r.Context(), actor, "", "")
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Failed to load merchant", err.Error())
		return
	}
	var found *domain.Vendor
	for i := range vendors {
		if vendors[i].ID == vid {
			found = &vendors[i]
			break
		}
	}
	if found == nil {
		h.renderError(w, r, actor, sess, http.StatusNotFound, "Merchant not found", "The requested merchant does not exist.")
		return
	}
	locs := make([]MerchantLocationView, 0, len(found.Locations))
	for _, l := range found.Locations {
		lst := l.Status
		if lst == "" {
			lst = "active"
		}
		locs = append(locs, MerchantLocationView{
			ID:            l.ID,
			DisplayName:   l.DisplayName,
			Address:       l.Address,
			Locality:      l.Locality,
			Country:       l.Country,
			StoreNumber:   l.StoreNumber,
			Status:        lst,
			SourceCaseIDs: l.SourceCaseIDs,
			CanDelete:     l.CanDelete,
		})
	}
	vst := found.Status
	if vst == "" {
		vst = "active"
	}
	data := h.basePageData(r, actor, sess, found.CanonicalName, "merchants", 0)
	data.MerchantDetail = &MerchantDetailView{
		ID:            found.ID,
		CanonicalName: found.CanonicalName,
		Aliases:       strings.Join(found.Aliases, ", "),
		Status:        vst,
		SourceCaseIDs: found.SourceCaseIDs,
		CanDelete:     found.CanDelete,
		Locations:     locs,
		Notice:        strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:         strings.TrimSpace(r.URL.Query().Get("error")),
	}
	h.render(w, r, http.StatusOK, "merchant_detail", data)
}

func (h *appHandler) handleMerchantLocationPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	vid := r.PathValue("id")
	if _, err := h.svc.CreateVendorLocation(r.Context(), actor, vid, records.CreateVendorLocationInput{
		DisplayName: r.FormValue("display_name"),
		Address:     r.FormValue("address"),
		Locality:    r.FormValue("locality"),
		StoreNumber: r.FormValue("store_number"),
	}); err != nil {
		http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?notice="+url.QueryEscape("Location added"), http.StatusSeeOther)
}

func (h *appHandler) handleMerchantPromotePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	vid := r.PathValue("id")
	if _, err := h.svc.PromoteProvisionalVendor(r.Context(), actor, vid); err != nil {
		http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?notice="+url.QueryEscape("Merchant promoted"), http.StatusSeeOther)
}

func (h *appHandler) handleMerchantDeletePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	vid := r.PathValue("id")
	if err := h.svc.DeleteProvisionalVendor(r.Context(), actor, vid); err != nil {
		http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/merchants?notice="+url.QueryEscape("Provisional merchant deleted"), http.StatusSeeOther)
}

func (h *appHandler) handleMerchantLocationPromotePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	vid := r.PathValue("id")
	lid := r.PathValue("loc_id")
	if _, err := h.svc.PromoteProvisionalVendorLocation(r.Context(), actor, vid, lid); err != nil {
		http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?notice="+url.QueryEscape("Branch promoted"), http.StatusSeeOther)
}

func (h *appHandler) handleMerchantLocationDeletePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	vid := r.PathValue("id")
	lid := r.PathValue("loc_id")
	if err := h.svc.DeleteProvisionalVendorLocation(r.Context(), actor, vid, lid); err != nil {
		http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/merchants/"+url.PathEscape(vid)+"?notice="+url.QueryEscape("Provisional branch deleted"), http.StatusSeeOther)
}

// --- Rules & Notes ---

func (h *appHandler) handleRulesGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	gid := strings.TrimSpace(r.URL.Query().Get("group_id"))
	ctxPayload, err := h.svc.GetContext(r.Context(), actor, gid, "")
	if err != nil {
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Failed to load rules", err.Error())
		return
	}
	rv := &RulesView{
		GroupID: gid,
		Notice:  strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:   strings.TrimSpace(r.URL.Query().Get("error")),
	}
	if gid != "" {
		rv.Guide = h.buildGuideEditorView(
			r, actor, sess, "group", gid,
			"Group processing guide",
			"Shared living guidance for records in this group.",
			"/rules?group_id="+url.QueryEscape(gid),
		)
	} else {
		rv.Guide = h.buildGuideEditorView(
			r, actor, sess, "queue", "",
			"Inbox processing guide",
			"Living Markdown instructions shared with authorized assistants when triaging your inbox.",
			"/rules",
		)
	}
	activeGuideID := ""
	if rv.Guide != nil {
		activeGuideID = rv.Guide.NoteID
	}
	for _, n := range ctxPayload.Notes {
		if (gid == "" && n.ScopeKind == "account") || (gid != "" && n.GroupID != nil && *n.GroupID == gid) {
			if (activeGuideID != "" && n.ID == activeGuideID) || (strings.TrimSpace(n.Title) == "" && ((gid == "" && n.ContextKind == "queue") || (gid != "" && n.ContextKind == "group"))) {
				continue
			}
			rv.Notes = append(rv.Notes, NoteRuleView{ID: n.ID, Title: n.Title, Body: n.Body})
		}
	}
	for _, rl := range ctxPayload.Rules {
		if (gid == "" && rl.ScopeKind == "account") || (gid != "" && rl.GroupID != nil && *rl.GroupID == gid) {
			rv.Rules = append(rv.Rules, NoteRuleView{ID: rl.ID, Title: rl.Title, Body: rl.Body, Enabled: rl.Enabled})
		}
	}
	if tpls, tErr := h.svc.ListPromptTemplates(r.Context(), actor); tErr == nil {
		rv.PromptTemplates = tpls
	}
	data := h.basePageData(r, actor, sess, "Rules & notes", "rules", 0)
	data.Rules = rv
	h.render(w, r, http.StatusOK, "rules", data)
}

func (h *appHandler) handlePromptTemplateUpsertPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if _, err := h.svc.UpsertPromptTemplate(r.Context(), actor, records.UpsertPromptTemplateInput{
		ID:           strings.TrimSpace(r.FormValue("id")),
		Name:         r.FormValue("name"),
		Description:  r.FormValue("description"),
		BodyTemplate: r.FormValue("body_template"),
	}); err != nil {
		http.Redirect(w, r, "/rules?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rules?notice="+url.QueryEscape("Prompt template saved"), http.StatusSeeOther)
}

func (h *appHandler) handlePromptTemplateDeletePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if err := h.svc.DeletePromptTemplate(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, "/rules?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rules?notice="+url.QueryEscape("Prompt template deleted"), http.StatusSeeOther)
}

func toContextualNoteViews(notes []domain.ContextNote) []ContextualNoteView {
	out := make([]ContextualNoteView, 0, len(notes))
	for _, n := range notes {
		out = append(out, ContextualNoteView{
			ID:             n.ID,
			ContextKind:    n.ContextKind,
			TargetID:       n.TargetID,
			Title:          n.Title,
			Body:           n.Body,
			CurrentVersion: n.CurrentVersion,
			UpdatedAt:      n.UpdatedAt,
		})
	}
	return out
}

func safeReturnPath(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return fallback
	}
	return s
}

func (h *appHandler) handleNoteUpsertPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	gid := strings.TrimSpace(r.FormValue("group_id"))
	var gidPtr *string
	defaultDest := "/rules"
	if gid != "" {
		gidPtr = &gid
		defaultDest = "/groups/" + url.PathEscape(gid) + "?tab=rules"
	}
	dest := safeReturnPath(r.FormValue("return_to"), defaultDest)
	var expectedVer *int64
	if rawVer := strings.TrimSpace(r.FormValue("expected_version")); rawVer != "" {
		if v, err := strconv.ParseInt(rawVer, 10, 64); err == nil && v > 0 {
			expectedVer = &v
		}
	}
	if _, err := h.svc.UpsertNote(r.Context(), actor, records.UpsertNoteInput{
		ID:              strings.TrimSpace(r.FormValue("id")),
		GroupID:         gidPtr,
		ContextKind:     strings.TrimSpace(r.FormValue("context_kind")),
		TargetID:        strings.TrimSpace(r.FormValue("target_id")),
		Title:           r.FormValue("title"),
		Body:            r.FormValue("body"),
		ExpectedVersion: expectedVer,
	}); err != nil {
		sep := "?"
		if strings.Contains(dest, "?") {
			sep = "&"
		}
		http.Redirect(w, r, dest+sep+"error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	sep := "?"
	if strings.Contains(dest, "?") {
		sep = "&"
	}
	http.Redirect(w, r, dest+sep+"notice="+url.QueryEscape("Note saved"), http.StatusSeeOther)
}

func (h *appHandler) handleRuleUpsertPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	gid := strings.TrimSpace(r.FormValue("group_id"))
	var gidPtr *string
	dest := "/rules"
	if gid != "" {
		gidPtr = &gid
		dest = "/groups/" + url.PathEscape(gid) + "?tab=rules"
	}
	enabled := true
	if _, err := h.svc.UpsertRule(r.Context(), actor, records.UpsertRuleInput{
		GroupID: gidPtr,
		Title:   r.FormValue("title"),
		Body:    r.FormValue("body"),
		Enabled: &enabled,
	}); err != nil {
		http.Redirect(w, r, dest+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	sep := "?"
	if strings.Contains(dest, "?") {
		sep = "&"
	}
	http.Redirect(w, r, dest+sep+"notice="+url.QueryEscape("Rule saved"), http.StatusSeeOther)
}

// --- AI Connections & MCP ---

func (h *appHandler) renderConnections(w http.ResponseWriter, r *http.Request, actor *domain.Actor, sess *domain.Session, revealed *RevealedSecretView, notice, errMsg string, status int) {
	data := h.basePageData(r, actor, sess, "AI Connections", "connections", 0)
	groupNames := map[string]string{}
	for _, g := range data.Groups {
		groupNames[g.ID] = g.DisplayName
	}
	mcpURL := ""
	if h.cfg.PublicURL != "" {
		mcpURL = strings.TrimRight(h.cfg.PublicURL, "/") + "/mcp"
	} else {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		mcpURL = fmt.Sprintf("%s://%s/mcp", scheme, r.Host)
	}
	cv := &ConnectionsView{
		MCPURL:         mcpURL,
		OAuthEnabled:   h.cfg.PublicURL != "",
		AllowDCR:       h.cfg.PublicURL != "" && h.cfg.OAuthAllowDCR,
		RevealedSecret: revealed,
		Notice:         notice,
		Error:          errMsg,
	}
	for _, st := range domain.PermissionStories() {
		cv.Stories = append(cv.Stories, struct {
			ID           string
			Label        string
			Description  string
			Restrictions string
			Default      bool
			Implemented  bool
		}{
			ID:           st.ID,
			Label:        st.Label,
			Description:  st.Description,
			Restrictions: st.Restrictions,
			Default:      st.Default,
			Implemented:  st.Implemented,
		})
	}
	if tokens, err := h.svc.ListAgentTokens(r.Context(), actor); err == nil {
		for _, tok := range tokens {
			cv.Tokens = append(cv.Tokens, TokenRowView{
				ID:        tok.ID,
				Name:      tok.Name,
				Prefix:    tok.TokenPrefix,
				Boundary:  formatBoundarySummary(tok.GroupAccessMode, tok.AllowedGroupIDs, tok.AllowUncategorized, groupNames),
				RevokedAt: tok.RevokedAt,
			})
		}
	}
	if clients, err := h.svc.ListOAuthClients(r.Context(), actor); err == nil {
		for _, cl := range clients {
			cv.OAuthClients = append(cv.OAuthClients, OAuthClientRowView{
				ID:           cl.ID,
				Name:         cl.Name,
				Source:       cl.RegistrationSource,
				AuthMethod:   cl.TokenEndpointAuthMethod,
				RedirectURIs: cl.RedirectURIs,
				Boundary:     formatBoundarySummary(cl.GroupAccessMode, cl.AllowedGroupIDs, cl.AllowUncategorized, groupNames),
				RevokedAt:    cl.RevokedAt,
			})
		}
	}
	if grants, err := h.svc.ListOAuthGrants(r.Context(), actor); err == nil {
		for _, gr := range grants {
			lastUsed := gr.LastUsedAt
			if len(lastUsed) >= 19 {
				lastUsed = strings.Replace(lastUsed[:19], "T", " ", 1)
			}
			cv.OAuthGrants = append(cv.OAuthGrants, OAuthGrantRowView{
				ID:         gr.ID,
				ClientID:   gr.ClientID,
				ClientName: gr.ClientName,
				Boundary:   formatBoundarySummary(gr.GroupAccessMode, gr.AllowedGroupIDs, gr.AllowUncategorized, groupNames),
				LastUsedAt: lastUsed,
				RevokedAt:  gr.RevokedAt,
			})
		}
	}
	data.Connections = cv
	h.render(w, r, status, "connections", data)
}

func (h *appHandler) handleConnectionsGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	h.renderConnections(w, r, actor, sess, nil, strings.TrimSpace(r.URL.Query().Get("notice")), strings.TrimSpace(r.URL.Query().Get("error")), http.StatusOK)
}

func (h *appHandler) handleTokenCreatePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	allAccess := r.FormValue("data_access") == "all"
	mode := domain.GroupAccessNone
	if allAccess {
		mode = domain.GroupAccessAll
	}
	rawTok, _, err := h.svc.CreateAgentToken(r.Context(), actor, records.CreateAgentTokenInput{
		Name:               strings.TrimSpace(r.FormValue("name")),
		PermissionStories:  r.Form["permission_stories"],
		GroupAccessMode:    mode,
		AllowUncategorized: &allAccess,
	})
	if err != nil {
		h.renderConnections(w, r, actor, sess, nil, "", err.Error(), httpStatusForError(err))
		return
	}
	h.renderConnections(w, r, actor, sess, &RevealedSecretView{
		Title: "Agent API key (shown once)",
		Note:  "Save this API key somewhere safe. It cannot be viewed again after leaving this page.",
		Items: []struct {
			Label string
			Value string
		}{{Label: "API key", Value: rawTok}},
	}, "Agent token created", "", http.StatusOK)
}

func (h *appHandler) handleTokenRevokePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if err := h.svc.RevokeAgentToken(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, "/connections?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/connections?notice="+url.QueryEscape("Agent token revoked"), http.StatusSeeOther)
}

func (h *appHandler) handleTokenRotatePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	rawTok, _, err := h.svc.RotateAgentToken(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		h.renderConnections(w, r, actor, sess, nil, "", err.Error(), httpStatusForError(err))
		return
	}
	h.renderConnections(w, r, actor, sess, &RevealedSecretView{
		Title: "New agent API key (shown once)",
		Note:  "The previous key was revoked immediately. Save the replacement key now.",
		Items: []struct {
			Label string
			Value string
		}{{Label: "API key", Value: rawTok}},
	}, "Agent token regenerated", "", http.StatusOK)
}

func (h *appHandler) handleOAuthClientCreatePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	var uris []string
	for _, line := range strings.Split(r.FormValue("redirect_uris"), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			uris = append(uris, t)
		}
	}
	allAccess := r.FormValue("data_access") == "all"
	mode := domain.GroupAccessNone
	if allAccess {
		mode = domain.GroupAccessAll
	}
	var scopes []string
	if r.FormValue("offline_access") == "true" {
		scopes = append(scopes, domain.ScopeOfflineAccess)
	}
	cl, secret, err := h.svc.CreateOAuthClient(r.Context(), actor, records.CreateOAuthClientInput{
		Name:                    strings.TrimSpace(r.FormValue("name")),
		RedirectURIs:            uris,
		TokenEndpointAuthMethod: strings.TrimSpace(r.FormValue("token_endpoint_auth_method")),
		PermissionStories:       r.Form["permission_stories"],
		Scopes:                  scopes,
		GroupAccessMode:         mode,
		AllowUncategorized:      &allAccess,
	})
	if err != nil {
		h.renderConnections(w, r, actor, sess, nil, "", err.Error(), httpStatusForError(err))
		return
	}
	items := []struct {
		Label string
		Value string
	}{{Label: "App ID (OAuth Client ID)", Value: cl.ID}}
	note := "Public PKCE client — no secret required."
	if secret != "" {
		items = append(items, struct {
			Label string
			Value string
		}{Label: "Client Secret", Value: secret})
		note = "Save this client secret somewhere safe. It cannot be viewed again after leaving this page."
	}
	h.renderConnections(w, r, actor, sess, &RevealedSecretView{
		Title: "OAuth client registered",
		Note:  note,
		Items: items,
	}, "OAuth client registered", "", http.StatusOK)
}

func (h *appHandler) handleOAuthClientRevokePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if err := h.svc.RevokeOAuthClient(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, "/connections?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/connections?notice="+url.QueryEscape("OAuth client revoked"), http.StatusSeeOther)
}

func (h *appHandler) handleOAuthClientRotatePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	cl, secret, err := h.svc.RotateOAuthClientSecret(r.Context(), actor, r.PathValue("id"), true)
	if err != nil {
		h.renderConnections(w, r, actor, sess, nil, "", err.Error(), httpStatusForError(err))
		return
	}
	h.renderConnections(w, r, actor, sess, &RevealedSecretView{
		Title: "New OAuth client secret (shown once)",
		Note:  "Existing grants were revoked. Update your assistant with the new secret.",
		Items: []struct {
			Label string
			Value string
		}{
			{Label: "App ID (OAuth Client ID)", Value: cl.ID},
			{Label: "Client Secret", Value: secret},
		},
	}, "OAuth client secret regenerated", "", http.StatusOK)
}

func (h *appHandler) handleOAuthGrantRevokePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if err := h.svc.RevokeOAuthGrant(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, "/connections?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/connections?notice="+url.QueryEscape("OAuth grant revoked"), http.StatusSeeOther)
}

// --- Settings ---

func (h *appHandler) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	data := h.basePageData(r, actor, sess, "Settings", "settings", 0)
	sv := &SettingsView{
		Timezone:     actor.Timezone,
		ParentGroups: data.Groups,
		IsAdmin:      actor.IsAdmin,
		Notice:       strings.TrimSpace(r.URL.Query().Get("notice")),
		Error:        strings.TrimSpace(r.URL.Query().Get("error")),
	}
	if contacts, err := h.svc.ListContacts(r.Context(), actor); err == nil {
		for _, ct := range contacts {
			sv.Contacts = append(sv.Contacts, ContactRowView{ID: ct.ID, DisplayName: ct.DisplayName})
		}
	}
	if actor.IsAdmin {
		if users, err := h.svc.ListAccounts(r.Context(), actor); err == nil {
			for _, u := range users {
				sv.Users = append(sv.Users, AccountRowView{DisplayName: u.DisplayName, Email: u.Email, IsAdmin: u.IsAdmin})
			}
		}
	}
	data.Settings = sv
	h.render(w, r, http.StatusOK, "settings", data)
}

func (h *appHandler) handleSettingsPreferencesPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	tz, err := h.svc.SetAccountTimezone(r.Context(), actor, r.FormValue("timezone"))
	if err != nil {
		http.Redirect(w, r, "/settings?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := "Display timezone updated to UTC (default)"
	if tz != "" {
		msg = "Display timezone updated to " + tz
	}
	http.Redirect(w, r, "/settings?notice="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *appHandler) handleSettingsGroupPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	var namePtr, parentPtr *string
	if n := strings.TrimSpace(r.FormValue("name")); n != "" {
		namePtr = &n
	}
	if pid := strings.TrimSpace(r.FormValue("parent_id")); pid != "" {
		parentPtr = &pid
	}
	var members []records.GroupMemberInput
	if cid := strings.TrimSpace(r.FormValue("contact_id")); cid != "" {
		members = append(members, records.GroupMemberInput{PartyKind: domain.PartyContact, PartyID: cid})
	}
	g, err := h.svc.CreateGroup(r.Context(), actor, records.CreateGroupInput{
		Name:            namePtr,
		ParentID:        parentPtr,
		DefaultCurrency: strings.TrimSpace(r.FormValue("default_currency")),
		Members:         members,
	})
	if err != nil {
		http.Redirect(w, r, "/settings?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/groups/"+url.PathEscape(g.ID)+"?notice="+url.QueryEscape("Group created"), http.StatusSeeOther)
}

func (h *appHandler) handleSettingsUserPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	if _, err := h.svc.CreateUser(r.Context(), actor, records.BootstrapInput{
		DisplayName: r.FormValue("display_name"),
		Email:       r.FormValue("email"),
		Password:    r.FormValue("password"),
	}, false); err != nil {
		http.Redirect(w, r, "/settings?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?notice="+url.QueryEscape("User created"), http.StatusSeeOther)
}
