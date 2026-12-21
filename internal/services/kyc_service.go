package services

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/rachfinance/digitalfx/internal/clients/metamap"
	"github.com/rachfinance/digitalfx/internal/clients/nilos"
	"github.com/rachfinance/digitalfx/internal/clients/nomba"
	"github.com/rachfinance/digitalfx/internal/config"
	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
	"github.com/rachfinance/digitalfx/internal/kyc"
	"github.com/rachfinance/digitalfx/internal/pkg/email"
)

type KYCService struct {
	pool        *pgxpool.Pool
	cfg         *config.Config
	logger      *zap.Logger
	provider    kyc.KYCProvider
	emailClient *email.Client
	notif       *NotificationService
	nilosClient *nilos.Client
	nombaClient *nomba.Client
	// uploads re-signs stored document objects for staff review (manual KYC).
	uploads *UploadService
}

func NewKYCService(pool *pgxpool.Pool, cfg *config.Config, logger *zap.Logger, provider kyc.KYCProvider, emailClient *email.Client, notif *NotificationService, nilosClient *nilos.Client, nombaClient *nomba.Client) *KYCService {
	return &KYCService{pool: pool, cfg: cfg, logger: logger, provider: provider, emailClient: emailClient, notif: notif, nilosClient: nilosClient, nombaClient: nombaClient}
}

func (s *KYCService) GetStatus(ctx context.Context, userID uuid.UUID) (string, error) {
	q := db.New(s.pool)
	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return "", ErrUserNotFound
	}
	return user.KycStatus, nil
}

func (s *KYCService) ListDocuments(ctx context.Context, userID uuid.UUID) ([]db.KycDocument, error) {
	q := db.New(s.pool)
	return q.GetKYCDocumentsByUserID(ctx, userID)
}

type UploadDocumentInput struct {
	UserID  uuid.UUID
	DocType string
	DocURL  string
}

func (s *KYCService) UploadDocument(ctx context.Context, in UploadDocumentInput) (*db.KycDocument, error) {
	q := db.New(s.pool)

	// SECURITY: the reference must point to a file this customer uploaded —
	// otherwise a customer could attach someone else's document to their file.
	if s.uploads != nil {
		if _, ok := s.uploads.OwnedObject(in.DocURL, in.UserID); !ok {
			return nil, ErrKYCDocumentNotOwned
		}
	}

	if s.ManualMode() {
		user, err := q.GetUserByID(ctx, in.UserID)
		if err != nil {
			return nil, ErrUserNotFound
		}
		switch user.KycStatus {
		case "submitted", "under_review", "processing", "approved":
			return nil, ErrKYCFileLocked
		}
		// Manual mode: uploading does not queue the file — the explicit
		// submission (POST /kyc/init) does, once every required document is in.
		doc, err := q.CreateKYCDocument(ctx, db.CreateKYCDocumentParams{
			UserID:  in.UserID,
			DocType: in.DocType,
			DocURL:  in.DocURL,
		})
		if err != nil {
			return nil, fmt.Errorf("create kyc document: %w", err)
		}
		return &doc, nil
	}

	doc, err := q.CreateKYCDocument(ctx, db.CreateKYCDocumentParams{
		UserID:  in.UserID,
		DocType: in.DocType,
		DocURL:  in.DocURL,
	})
	if err != nil {
		return nil, fmt.Errorf("create kyc document: %w", err)
	}

	// Queue the file for review only when it is actually reviewable: the intake
	// form must have been accepted. A document alone (no intake, no identity
	// check) used to flip the customer to "submitted", which showed an empty
	// file as complete in the admin console. A decided or in-flight status is
	// never overwritten by a later upload.
	user, err := q.GetUserByID(ctx, in.UserID)
	if err != nil {
		s.logger.Error("load user after kyc document upload", zap.Error(err))
		return &doc, nil
	}
	if shouldQueueAfterDocument(user.KycStatus, s.intakeSubmitted(ctx, q, in.UserID)) {
		if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{
			ID:        in.UserID,
			KycStatus: "submitted",
		}); err != nil {
			s.logger.Error("update kyc status", zap.Error(err))
		}
	}

	return &doc, nil
}

// shouldQueueAfterDocument decides whether a document upload moves the
// customer to "submitted" (admin review queue): only from an undecided state
// (pending / rejected) and only once the intake form has been accepted.
func shouldQueueAfterDocument(kycStatus string, intakeSubmitted bool) bool {
	if !intakeSubmitted {
		return false
	}
	switch kycStatus {
	case "", "pending", "rejected":
		return true
	}
	return false
}

// intakeSubmitted reports whether the customer's intake form was accepted.
func (s *KYCService) intakeSubmitted(ctx context.Context, q *db.Queries, userID uuid.UUID) bool {
	intake, err := q.GetKYCIntake(ctx, userID)
	return err == nil && intake.Status == IntakeStatusSubmitted
}

// ─── MetaMap ──────────────────────────────────────────────────────────────────

type MetaMapVerificationResult struct {
	ApplicantID    string `json:"applicant_id"`
	IdentityAccess string `json:"identity_access"` // SDK token for the mobile client
	FlowID         string `json:"flow_id"`
	Status         string `json:"status"`
}

// InitiateKYC generates an access token for the configured KYC provider (e.g. Sumsub).
// If the user previously started the process, providing the same user ID resumes it.
func (s *KYCService) InitiateKYC(ctx context.Context, userID uuid.UUID) (*kyc.VerificationSession, error) {
	q := db.New(s.pool)

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	// Gate: our own KYC intake must be SUBMITTED before the Sumsub SDK dialog is
	// launched. This is what makes the frontend/mobile show our form first and
	// only then pop the Sumsub flow.
	intake, ierr := q.GetKYCIntake(ctx, userID)
	if ierr != nil || intake.Status != IntakeStatusSubmitted {
		s.logger.Info("KYC start refused: intake form not submitted yet",
			zap.String("user_id", userID.String()))
		return nil, ErrKYCIntakeRequired
	}

	// Manual mode: no vendor session — queue the file for staff review.
	if s.ManualMode() {
		return s.submitManualReview(ctx, q, user, intake)
	}

	emailStr := ""
	if user.Email != nil {
		emailStr = *user.Email
	}

	session, err := s.provider.Initiate(ctx, userID.String(), user.PhoneNumber, emailStr)
	if err != nil {
		return nil, fmt.Errorf("kyc %s initiate: %w", s.provider.Name(), err)
	}
	defer s.rememberSession(ctx, userID, session.ExternalID)

	// Mark identity verification as started (resume-friendly): the Sumsub SDK is
	// now open. Never regresses a later in_review/terminal state.
	if err := q.MarkKYCIdentityStarted(ctx, userID); err != nil {
		s.logger.Error("mark kyc identity started", zap.Error(err))
	}

	return session, nil
}

// ─── KYC Intake (collected before the Sumsub dialog) ──────────────────────────

// ErrKYCIntakeRequired is returned by InitiateKYC when the user has not yet
// completed our own KYC intake form. The frontend/mobile must collect the
// intake fields (GET /kyc/requirements → POST /kyc/intake) before the Sumsub
// SDK dialog is launched.
var ErrKYCIntakeRequired = errors.New("kyc intake required: complete the KYC form before starting identity verification")

// IntakeFieldSpec describes one field the frontend should render on the intake
// form. Options is populated for enum-like fields (e.g. source_of_funds).
// Group/Order drive the multi-step stepper (see the group constants below).
type IntakeFieldSpec struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Type     string   `json:"type"` // text | date | select | country | boolean | repeatable
	Required bool     `json:"required"`
	Options  []string `json:"options,omitempty"`
	Help     string   `json:"help,omitempty"`
	Group    string   `json:"group,omitempty"` // identity | address | contact | financial
	Order    int      `json:"order,omitempty"` // sort within the group
}

// Stepper group ids (drive the mobile multi-step form).
const (
	GroupIdentity  = "identity"
	GroupAddress   = "address"
	GroupContact   = "contact"
	GroupFinancial = "financial"
)

// KYC document types. The business set mirrors the Nilos merchant-onboarding
// requirements — these documents are collected here and submitted to Nilos
// during account provisioning. Upload each via POST /kyc/documents with the
// matching doc_type.
const (
	DocCertificateOfIncorporation = "certificate_of_incorporation"
	DocDirectorRegister           = "director_register"
	DocShareholderRegister        = "shareholder_register"
	DocArticlesOfAssociation      = "articles_of_association"
	DocProofOfAddress             = "proof_of_address"
	DocProofOfCompanyActivity     = "proof_of_company_activity"
	DocBusinessBankStatement      = "business_bank_statement"
	DocProofOfImports             = "proof_of_imports"
	DocProofOfWealth              = "proof_of_wealth" // UBO/director
	DocIDDocument                 = "id_document"     // UBO/director
	DocIDVLiveness                = "idv_liveness"    // 1 director, via Sumsub
	// Manual mode (KYC_PROVIDER=manual) replaces the vendor ID + liveness check.
	DocIDDocumentBack = "id_document_back" // back side of a national ID / driving licence
	DocSelfieWithID   = "selfie_with_id"   // selfie holding the ID next to the face
)

// Verification modes reported to the app (drives the last step of the journey).
const (
	VerificationModeProvider = "provider" // vendor SDK (Didit / Sumsub / MetaMap)
	VerificationModeManual   = "manual"   // ID + selfie uploads, staff decision
)

// manualIdentityDocuments are the identity proofs collected in manual mode,
// in place of the vendor's ID scan + liveness check.
func manualIdentityDocuments(scope string) []DocumentSpec {
	return []DocumentSpec{
		{Key: DocIDDocument, Label: "Government-issued ID (front)", Required: true, AppliesTo: "all", Scope: scope, Help: "National ID card, passport, driving licence or residence permit — valid (not expired), all four corners visible, text readable, no flash glare."},
		{Key: DocIDDocumentBack, Label: "Government-issued ID (back)", Required: false, AppliesTo: "all", Scope: scope, Help: "Required for a national ID card, driving licence or residence permit. Not needed for a passport."},
		{Key: DocSelfieWithID, Label: "Selfie holding your ID", Required: true, AppliesTo: "all", Scope: scope, Help: "A clear photo of your face holding the same ID next to it. Face and ID must both be readable; no filters, sunglasses or hat."},
	}
}

// DocumentSpec describes a document the customer must upload (via POST
// /kyc/documents). AppliesTo scopes conditional documents; Scope indicates
// whether it concerns the company or a UBO/director.
type DocumentSpec struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	Required     bool   `json:"required"`
	AppliesTo    string `json:"applies_to"`               // all | importers | eur_gbp_nre
	Scope        string `json:"scope"`                    // company | director_ubo
	MaxAgeMonths int    `json:"max_age_months,omitempty"` // freshness requirement, if any
	Help         string `json:"help,omitempty"`
}

// IntakeOptions drives the conditional parts of the business (KYB) requirements.
type IntakeOptions struct {
	IsImporter bool // adds the Proof of Imports document
	NeedsNRE   bool // EUR/GBP non-resident-entity extras (counterparties, proof of wealth, contact)
	Manual     bool // KYC_PROVIDER=manual: ID + selfie uploads instead of the vendor check
}

// IntakeRequirements is the full, account-type-aware checklist the frontend
// renders: structured fields, document uploads, notes, plus any previously-saved
// answers (for prefill/resume) and the intake status.
type IntakeRequirements struct {
	AccountType      string                 `json:"account_type"`
	VerificationMode string                 `json:"verification_mode"` // provider | manual
	IntakeStatus     string                 `json:"intake_status"`     // not_started | draft | submitted
	Completed        bool                   `json:"completed"`         // back-compat (== intake_status submitted)
	Values           map[string]interface{} `json:"values"`            // saved answers, prefills the form
	Fields           []IntakeFieldSpec      `json:"fields"`
	Documents        []DocumentSpec         `json:"documents,omitempty"`
	Notes            []string               `json:"notes,omitempty"`
}

// Intake + identity status constants.
const (
	IntakeStatusNotStarted = "not_started"
	IntakeStatusDraft      = "draft"
	IntakeStatusSubmitted  = "submitted"

	IdentityNotStarted = "not_started"
	IdentityInProgress = "in_progress"
	IdentityInReview   = "in_review"
	IdentityApproved   = "approved"
	IdentityRejected   = "rejected"
	IdentityResubmit   = "resubmit"
)

// personIdentityFields are the ADDITIONAL identity + address + AML fields the
// intake collects for an individual or a business's authorised representative.
// Fields already captured at registration are intentionally NOT re-collected
// here: first/last name, country, BVN (all from signup), and — for business —
// the company profile. BVN is never asked here; it is optional at signup and, if
// absent, the customer simply does not get a Nigerian (NGN) account.
func personIdentityFields() []IntakeFieldSpec {
	sourceOfFunds := []string{"Salary", "Business Income", "Savings", "Investment", "Inheritance", "Gift", "Other"}
	purpose := []string{"Personal Use", "Business Payments", "Remittance", "Savings", "Trading", "Other"}
	return []IntakeFieldSpec{
		{Key: "date_of_birth", Label: "Date of Birth", Type: "date", Required: true, Help: "YYYY-MM-DD", Group: GroupIdentity, Order: 1},
		{Key: "nationality", Label: "Nationality", Type: "country", Required: true, Group: GroupIdentity, Order: 2},
		{Key: "bvn", Label: "BVN (Bank Verification Number)", Type: "text", Required: false, Help: "11 digits. Optional - provide to activate your Nigerian (NGN) account.", Group: GroupIdentity, Order: 3},
		{Key: "occupation", Label: "Occupation", Type: "text", Required: true, Group: GroupIdentity, Order: 4},
		{Key: "address_line1", Label: "Address Line 1", Type: "text", Required: true, Group: GroupAddress, Order: 1},
		{Key: "address_line2", Label: "Address Line 2", Type: "text", Required: false, Group: GroupAddress, Order: 2},
		{Key: "city", Label: "City", Type: "text", Required: true, Group: GroupAddress, Order: 3},
		{Key: "state", Label: "State / Province", Type: "text", Required: false, Group: GroupAddress, Order: 4},
		{Key: "postal_code", Label: "Postal Code", Type: "text", Required: false, Group: GroupAddress, Order: 5},
		{Key: "source_of_funds", Label: "Source of Funds", Type: "select", Required: true, Options: sourceOfFunds, Group: GroupFinancial, Order: 1},
		{Key: "purpose_of_account", Label: "Purpose of Account", Type: "select", Required: true, Options: purpose, Group: GroupFinancial, Order: 2},
	}
}

// BuildIntakeRequirements returns the complete, account-type-aware intake
// checklist. Individuals complete identity fields (ID + liveness are handled by
// the Sumsub dialog afterwards). Businesses (KYB) additionally submit the Nilos
// merchant-onboarding document set, with extra items for importers and for
// EUR/GBP non-resident entities (NRE).
func BuildIntakeRequirements(accountType string, opts IntakeOptions) IntakeRequirements {
	mode := VerificationModeProvider
	if opts.Manual {
		mode = VerificationModeManual
	}
	if accountType != "business" {
		docs := []DocumentSpec{
			{Key: DocProofOfAddress, Label: "Proof of Address", Required: false, AppliesTo: "all", Scope: "director_ubo", MaxAgeMonths: 3, Help: "Utility bill or bank statement, issued within the last 3 months"},
		}
		idNote := "Your ID document and liveness check are completed via the identity-verification dialog after this form."
		if opts.Manual {
			docs = append(manualIdentityDocuments("director_ubo"), docs...)
			idNote = "Upload your ID and a selfie holding it, then submit your file: our compliance team reviews it manually (usually within 1 business day)."
		}
		return IntakeRequirements{
			AccountType:      accountType,
			VerificationMode: mode,
			Fields:           personIdentityFields(),
			Documents:        docs,
			Notes: []string{
				"Your name and country come from signup and are not re-collected here.",
				idNote,
				"BVN is optional. Provide it here to activate your Nigerian (NGN) account; without it, no NGN account is created.",
			},
		}
	}

	// ── Business (KYB) — authorised representative identity ──────────────────
	fields := personIdentityFields()
	for i := range fields {
		switch fields[i].Key {
		case "address_line1":
			fields[i].Label = "Registered Business Address Line 1"
		case "occupation":
			fields[i].Label = "Role / Position"
		}
	}
	// Business context fields.
	fields = append(fields,
		IntakeFieldSpec{Key: "is_importer", Label: "Is your business an importer?", Type: "boolean", Required: true, Help: "Importers must additionally provide proof of imports", Group: GroupFinancial, Order: 3},
	)
	if opts.NeedsNRE {
		fields = append(fields,
			IntakeFieldSpec{Key: "top_3_counterparties", Label: "Top 3 Counterparties (inbound/outbound)", Type: "repeatable", Required: true, Help: "For each: country, business relationship, and purpose of payments (required for EUR/GBP accounts)", Group: GroupFinancial, Order: 4},
			IntakeFieldSpec{Key: "contact_email", Label: "Contact Email (UBO/Director)", Type: "text", Required: true, Group: GroupContact, Order: 1},
			IntakeFieldSpec{Key: "contact_phone", Label: "Contact Phone (UBO/Director)", Type: "text", Required: true, Group: GroupContact, Order: 2},
		)
	}

	// ── Company documents (Nilos merchant onboarding) ───────────────────────
	docs := []DocumentSpec{
		{Key: DocCertificateOfIncorporation, Label: "Certificate of Incorporation", Required: true, AppliesTo: "all", Scope: "company"},
		{Key: DocDirectorRegister, Label: "Director Register", Required: true, AppliesTo: "all", Scope: "company", MaxAgeMonths: 3, Help: "Dated within 3 months, signed by a director"},
		{Key: DocShareholderRegister, Label: "Shareholder Register", Required: true, AppliesTo: "all", Scope: "company", MaxAgeMonths: 3, Help: "Dated within 3 months, signed by a director"},
		{Key: DocArticlesOfAssociation, Label: "Articles of Association (MEMART)", Required: true, AppliesTo: "all", Scope: "company"},
		{Key: DocProofOfAddress, Label: "Proof of Company Address", Required: true, AppliesTo: "all", Scope: "company", MaxAgeMonths: 3, Help: "Utility bill or bank statement within the last 3 months. No mobile bills, personal utilities, or virtual-office statements. For USD accounts, the office IP address can be sufficient."},
		{Key: DocProofOfCompanyActivity, Label: "Proof of Company Activity", Required: true, AppliesTo: "all", Scope: "company", Help: "Recent invoices issued to clients. If no activity yet, a contract with future clients is accepted."},
		{Key: DocBusinessBankStatement, Label: "Business Bank Statement (past 90 days)", Required: true, AppliesTo: "all", Scope: "company", MaxAgeMonths: 3},
		{Key: DocProofOfImports, Label: "Proof of Imports", Required: opts.IsImporter, AppliesTo: "importers", Scope: "company", Help: "Air Waybill / Bill of Lading / CMR + Proof of Delivery, Customs Declaration, Freight/Courier Invoice. Related supplier invoices may also be accepted."},
		// UBOs & directors
		{Key: DocIDDocument, Label: "Director/UBO ID Document", Required: true, AppliesTo: "all", Scope: "director_ubo", Help: "Passport, National ID, Residence permit, or Driver's license (for each natural-person shareholder)"},
		{Key: DocProofOfAddress + "_ubo", Label: "Director/UBO Proof of Address", Required: true, AppliesTo: "all", Scope: "director_ubo", MaxAgeMonths: 3, Help: "Utility bill or bank statement, issued within the last 3 months"},
		{Key: DocProofOfWealth, Label: "Proof of Wealth (UBO/Director)", Required: opts.NeedsNRE, AppliesTo: "eur_gbp_nre", Scope: "director_ubo", Help: "Sale of asset, pay-slips, bank statements, or investment-account statements (required for EUR/GBP accounts)"},
	}

	if opts.Manual {
		// No vendor liveness: one director provides the back of the ID and a
		// selfie holding it (the front is the Director/UBO ID document above).
		manual := manualIdentityDocuments("director_ubo")
		docs = append(docs, manual[1], manual[2])
	} else {
		docs = append(docs, DocumentSpec{Key: DocIDVLiveness, Label: "Director Liveness Check (IDV)", Required: true, AppliesTo: "all", Scope: "director_ubo", Help: "Required for one director. Completed via the identity-verification dialog after this form."})
	}

	notes := []string{
		"All documents must be dated within the specified timeframes (registers & proofs of address within the last 3 months; bank statement within the last 90 days). Alternatives are accepted where noted.",
		"Where a shareholder is itself a company, also provide that company's Shareholder Register and Articles of Association.",
		"Company identity fields (legal name, registration number, industry, country of incorporation) and the representative's name and country were captured at signup and are reused — not re-collected here. BVN is optional in this form and activates the Nigerian (NGN) account.",
	}
	if opts.IsImporter {
		notes = append(notes, "As an importer, Proof of Imports documentation is required.")
	}
	if opts.NeedsNRE {
		notes = append(notes, "EUR/GBP accounts (non-resident entity) require the top-3 counterparties, proof of wealth, and contact information.")
	}
	if opts.Manual {
		notes = append(notes, "Once every required document is uploaded, submit your file: our compliance team reviews it manually.")
	}

	return IntakeRequirements{
		AccountType:      "business",
		VerificationMode: mode,
		Fields:           fields,
		Documents:        docs,
		Notes:            notes,
	}
}

// GetIntakeRequirements returns just the structured field schema for the given
// account type (backward-compatible helper used by intake validation). Use
// BuildIntakeRequirements for the full document-aware checklist.
func GetIntakeRequirements(accountType string) []IntakeFieldSpec {
	return BuildIntakeRequirements(accountType, IntakeOptions{NeedsNRE: accountType == "business"}).Fields
}

// IntakeRequirementsForUser resolves the user's account type and returns the
// full, document-aware intake checklist to render, with `completed` set if the
// intake was already submitted. Business (KYB) accounts get the Nilos merchant
// document set; EUR/GBP NRE requirements are on by default (every customer is
// provisioned EUR/GBP), and the importer flag reflects any prior answer.
func (s *KYCService) IntakeRequirementsForUser(ctx context.Context, userID uuid.UUID) (IntakeRequirements, error) {
	q := db.New(s.pool)
	user, uerr := q.GetUserByID(ctx, userID)
	if uerr != nil {
		return IntakeRequirements{}, ErrUserNotFound
	}

	opts := IntakeOptions{NeedsNRE: user.AccountType == "business", Manual: s.ManualMode()}
	intakeStatus := IntakeStatusNotStarted
	var savedValues map[string]interface{}
	if intake, ierr := q.GetKYCIntake(ctx, userID); ierr == nil {
		intakeStatus = intake.Status
		if intake.IsImporter != nil {
			opts.IsImporter = *intake.IsImporter
		}
		if len(intake.SavedValues) > 0 {
			_ = json.Unmarshal(intake.SavedValues, &savedValues)
		}
	}

	req := BuildIntakeRequirements(user.AccountType, opts)
	req.IntakeStatus = intakeStatus
	req.Completed = intakeStatus == IntakeStatusSubmitted
	req.Values = savedValues
	return req, nil
}

// Counterparty is one of a business's top counterparties (EUR/GBP NRE).
type Counterparty struct {
	Country      string `json:"country"`
	Relationship string `json:"relationship"`
	Purpose      string `json:"purpose"`
}

// SubmitIntakeInput is the payload for POST /kyc/intake. Fields captured at
// registration (name, country, company profile) are NOT part of this input —
// they are reused from the user record. BVN IS collected here (optional).
type SubmitIntakeInput struct {
	DateOfBirth      string // YYYY-MM-DD
	Nationality      string
	BVN              string // optional; 11 digits; activates the Nigerian (NGN) account
	AddressLine1     string
	AddressLine2     string
	City             string
	State            string
	PostalCode       string
	Occupation       string
	SourceOfFunds    string
	PurposeOfAccount string

	// Business (KYB) extras.
	IsImporter     *bool
	Counterparties []Counterparty
	ContactEmail   string
	ContactPhone   string
}

// SubmitIntake validates the collected fields against the account-type
// requirements and persists them (marking the intake completed). Registration
// fields (name, country) are copied from the user record into the intake
// snapshot but never re-asked. BVN is collected here (optional) and mirrored onto
// the user record; a Nigerian (NGN) account is only provisioned when a BVN is on
// file. Once this succeeds, InitiateKYC will issue the Sumsub token.
func (s *KYCService) SubmitIntake(ctx context.Context, userID uuid.UUID, in SubmitIntakeInput) (*db.KycIntake, error) {
	q := db.New(s.pool)
	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	// Validate required fields for the account type.
	values := map[string]string{
		"date_of_birth":      strings.TrimSpace(in.DateOfBirth),
		"nationality":        strings.TrimSpace(in.Nationality),
		"bvn":                strings.TrimSpace(in.BVN),
		"address_line1":      strings.TrimSpace(in.AddressLine1),
		"address_line2":      strings.TrimSpace(in.AddressLine2),
		"city":               strings.TrimSpace(in.City),
		"state":              strings.TrimSpace(in.State),
		"postal_code":        strings.TrimSpace(in.PostalCode),
		"occupation":         strings.TrimSpace(in.Occupation),
		"source_of_funds":    strings.TrimSpace(in.SourceOfFunds),
		"purpose_of_account": strings.TrimSpace(in.PurposeOfAccount),
		"contact_email":      strings.TrimSpace(in.ContactEmail),
		"contact_phone":      strings.TrimSpace(in.ContactPhone),
	}

	opts := IntakeOptions{NeedsNRE: user.AccountType == "business"}
	if in.IsImporter != nil {
		opts.IsImporter = *in.IsImporter
	}

	var missing []string
	for _, spec := range BuildIntakeRequirements(user.AccountType, opts).Fields {
		// boolean and repeatable (counterparties) are validated separately below.
		if spec.Type == "boolean" || spec.Type == "repeatable" {
			continue
		}
		if spec.Required && values[spec.Key] == "" {
			missing = append(missing, spec.Key)
		}
	}
	if len(missing) > 0 {
		// Field NAMES only — never the values (personal data).
		s.logger.Warn("KYC intake refused: missing required fields",
			zap.String("user_id", userID.String()), zap.String("account_type", user.AccountType),
			zap.Strings("missing_fields", missing))
		return nil, fmt.Errorf("missing required KYC fields: %s", strings.Join(missing, ", "))
	}
	// BVN is optional, but must be 11 digits when supplied.
	if bvn := values["bvn"]; bvn != "" && len(bvn) != 11 {
		s.logger.Warn("KYC intake refused: BVN is not 11 digits",
			zap.String("user_id", userID.String()), zap.Int("bvn_length", len(bvn)))
		return nil, fmt.Errorf("BVN must be exactly 11 digits")
	}
	// Business-specific validation: importer flag is mandatory; EUR/GBP (NRE)
	// businesses must list at least one counterparty.
	if user.AccountType == "business" {
		if in.IsImporter == nil {
			s.logger.Warn("KYC intake refused: missing required fields",
				zap.String("user_id", userID.String()), zap.Strings("missing_fields", []string{"is_importer"}))
			return nil, fmt.Errorf("missing required KYC fields: is_importer")
		}
		if opts.NeedsNRE && len(in.Counterparties) == 0 {
			s.logger.Warn("KYC intake refused: missing required fields",
				zap.String("user_id", userID.String()), zap.Strings("missing_fields", []string{"top_3_counterparties"}))
			return nil, fmt.Errorf("missing required KYC fields: top_3_counterparties")
		}
	}

	// Marshal counterparties to JSON for storage (nil when none supplied).
	var counterpartiesJSON []byte
	if len(in.Counterparties) > 0 {
		if b, mErr := json.Marshal(in.Counterparties); mErr == nil {
			counterpartiesJSON = b
		}
	}

	// BVN: prefer the value supplied in this intake; fall back to any existing one
	// so a resubmission without BVN does not wipe it.
	bvnPtr := user.Bvn
	if v := values["bvn"]; v != "" {
		bvnPtr = &v
	}

	// Snapshot the submitted answers into saved_values so a submitted user who
	// reopens the form sees it prefilled (round-trips the same shape the app sends).
	savedValues := map[string]interface{}{}
	for k, v := range values {
		if v != "" {
			savedValues[k] = v
		}
	}
	if user.AccountType == "business" {
		if in.IsImporter != nil {
			savedValues["is_importer"] = *in.IsImporter
		}
		if len(in.Counterparties) > 0 {
			savedValues["top_3_counterparties"] = in.Counterparties
		}
	}
	savedValuesJSON, _ := json.Marshal(savedValues)

	intake, err := q.UpsertKYCIntake(ctx, db.UpsertKYCIntakeParams{
		UserID:      userID,
		AccountType: user.AccountType,
		// Name / country are reused from the signup record (not re-asked).
		LegalFirstName:   ptrOrNil(user.FirstName),
		LegalLastName:    ptrOrNil(user.LastName),
		Country:          user.Country,
		Bvn:              bvnPtr,
		DateOfBirth:      ptrOrNil(values["date_of_birth"]),
		Nationality:      ptrOrNil(values["nationality"]),
		AddressLine1:     ptrOrNil(values["address_line1"]),
		AddressLine2:     ptrOrNil(values["address_line2"]),
		City:             ptrOrNil(values["city"]),
		State:            ptrOrNil(values["state"]),
		PostalCode:       ptrOrNil(values["postal_code"]),
		Occupation:       ptrOrNil(values["occupation"]),
		SourceOfFunds:    ptrOrNil(values["source_of_funds"]),
		PurposeOfAccount: ptrOrNil(values["purpose_of_account"]),
		IsImporter:       in.IsImporter,
		Counterparties:   counterpartiesJSON,
		ContactEmail:     ptrOrNil(values["contact_email"]),
		ContactPhone:     ptrOrNil(values["contact_phone"]),
		SavedValues:      savedValuesJSON,
	})
	if err != nil {
		return nil, fmt.Errorf("save kyc intake: %w", err)
	}

	// Mirror a newly-supplied BVN onto the user record so NGN (Nomba) provisioning
	// can attach it on KYC approval.
	if v := values["bvn"]; v != "" {
		if _, err := q.SetUserBVN(ctx, db.SetUserBVNParams{ID: userID, Bvn: &v}); err != nil {
			s.logger.Error("mirror bvn to user on intake", zap.Error(err))
		}
	}

	s.logger.Info("kyc intake completed", zap.String("user_id", userID.String()), zap.String("account_type", user.AccountType))
	return &intake, nil
}

// GetIntake returns the user's KYC intake record (or nil if none submitted yet).
func (s *KYCService) GetIntake(ctx context.Context, userID uuid.UUID) (*db.KycIntake, error) {
	q := db.New(s.pool)
	intake, err := q.GetKYCIntake(ctx, userID)
	if err != nil {
		return nil, nil
	}
	return &intake, nil
}

// SaveIntakeDraft persists partial intake progress WITHOUT validating required
// fields (called after each step / on back-out). Values merge into any existing
// draft (last-write-wins per key); a submitted intake is never downgraded.
func (s *KYCService) SaveIntakeDraft(ctx context.Context, userID uuid.UUID, values map[string]interface{}) (*db.KycIntake, error) {
	q := db.New(s.pool)
	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	if values == nil {
		values = map[string]interface{}{}
	}
	b, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("encode draft values: %w", err)
	}
	intake, err := q.SaveKYCIntakeDraft(ctx, db.SaveKYCIntakeDraftParams{
		UserID:      userID,
		AccountType: user.AccountType,
		SavedValues: b,
	})
	if err != nil {
		return nil, fmt.Errorf("save draft: %w", err)
	}
	return &intake, nil
}

// ─── Consolidated journey status ──────────────────────────────────────────────

// JourneyIntake / JourneyIdentity / JourneyStatus back GET /kyc/status.
type JourneyIntake struct {
	Status      string     `json:"status"` // not_started | draft | submitted
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
}

type JourneyIdentity struct {
	Status            string   `json:"status"` // not_started | in_progress | in_review | approved | rejected | resubmit
	ApplicantID       *string  `json:"applicant_id,omitempty"`
	ReviewAnswer      *string  `json:"review_answer,omitempty"`
	RejectLabels      []string `json:"reject_labels,omitempty"`
	ModerationComment *string  `json:"moderation_comment,omitempty"`
}

type JourneyStatus struct {
	VerificationMode string          `json:"verification_mode"` // provider | manual
	KycStatus        string          `json:"kyc_status"`        // back-compat: pending | approved | rejected
	Stage            string          `json:"stage"`             // canonical (see computeKYCStage)
	Intake           JourneyIntake   `json:"intake"`
	Identity         JourneyIdentity `json:"identity"`
}

// GetJourneyStatus returns the consolidated KYC journey status the app switches on.
func (s *KYCService) GetJourneyStatus(ctx context.Context, userID uuid.UUID) (*JourneyStatus, error) {
	q := db.New(s.pool)
	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	intakeStatus := IntakeStatusNotStarted
	var submittedAt *time.Time
	if intake, ierr := q.GetKYCIntake(ctx, userID); ierr == nil {
		intakeStatus = intake.Status
		submittedAt = intake.SubmittedAt
	}

	identity := JourneyIdentity{Status: IdentityNotStarted}
	if id, ierr := q.GetKYCIdentity(ctx, userID); ierr == nil {
		identity.Status = id.Status
		identity.ApplicantID = id.ApplicantID
		identity.ReviewAnswer = id.ReviewAnswer
		identity.ModerationComment = id.ModerationComment
		if len(id.RejectLabels) > 0 {
			_ = json.Unmarshal(id.RejectLabels, &identity.RejectLabels)
		}
	}

	mode := VerificationModeProvider
	if s.ManualMode() {
		mode = VerificationModeManual
	}
	return &JourneyStatus{
		VerificationMode: mode,
		KycStatus:        user.KycStatus,
		Stage:            computeKYCStage(user.KycStatus, intakeStatus, identity.Status),
		Intake:           JourneyIntake{Status: intakeStatus, SubmittedAt: submittedAt},
		Identity:         identity,
	}, nil
}

// computeKYCStage derives the single canonical stage the app keys off. Final
// decision (possibly admin-set) wins; then the identity sub-state; then intake.
func computeKYCStage(kycStatus, intakeStatus, identityStatus string) string {
	switch kycStatus {
	case "approved":
		return "approved"
	case "rejected":
		if identityStatus == IdentityResubmit {
			return "resubmit"
		}
		return "rejected"
	}
	switch identityStatus {
	case IdentityApproved:
		return "approved"
	case IdentityRejected:
		return "rejected"
	case IdentityResubmit:
		return "resubmit"
	case IdentityInReview:
		return "in_review"
	case IdentityInProgress:
		return "identity_started"
	}
	switch intakeStatus {
	case IntakeStatusSubmitted:
		return "submitted"
	case IntakeStatusDraft:
		return "draft"
	}
	return "not_started"
}

// ─── Admin KYC/KYB review ─────────────────────────────────────────────────────

// AdminKYCIntakeView is the collected intake, with counterparties parsed from
// JSONB (so the admin panel gets a real array, not a base64 blob).
type AdminKYCIntakeView struct {
	Status           string         `json:"status"`
	LegalFirstName   *string        `json:"legal_first_name,omitempty"`
	LegalLastName    *string        `json:"legal_last_name,omitempty"`
	DateOfBirth      *string        `json:"date_of_birth,omitempty"`
	Nationality      *string        `json:"nationality,omitempty"`
	BVN              *string        `json:"bvn,omitempty"`
	AddressLine1     *string        `json:"address_line1,omitempty"`
	AddressLine2     *string        `json:"address_line2,omitempty"`
	City             *string        `json:"city,omitempty"`
	State            *string        `json:"state,omitempty"`
	PostalCode       *string        `json:"postal_code,omitempty"`
	Country          *string        `json:"country,omitempty"`
	Occupation       *string        `json:"occupation,omitempty"`
	SourceOfFunds    *string        `json:"source_of_funds,omitempty"`
	PurposeOfAccount *string        `json:"purpose_of_account,omitempty"`
	IsImporter       *bool          `json:"is_importer,omitempty"`
	Counterparties   []Counterparty `json:"counterparties,omitempty"`
	ContactEmail     *string        `json:"contact_email,omitempty"`
	ContactPhone     *string        `json:"contact_phone,omitempty"`
	SubmittedAt      *time.Time     `json:"submitted_at,omitempty"`
}

// AdminKYCReview is the full picture an admin needs to approve/reject a user's
// KYC/KYB: the decision state, the fields the customer submitted, their uploaded
// documents, and (for business accounts) the company profile.
type AdminKYCReview struct {
	UserID            string              `json:"user_id"`
	AccountType       string              `json:"account_type"`
	KycStatus         string              `json:"kyc_status"`
	KycProviderStatus *string             `json:"kyc_provider_status,omitempty"`
	ManualOverride    bool                `json:"manual_override"`
	IntakeCompleted   bool                `json:"intake_completed"`
	VerificationMode  string              `json:"verification_mode"` // provider | manual
	IdentityStatus    string              `json:"identity_status"`
	Intake            *AdminKYCIntakeView `json:"intake"`
	Documents         []AdminKYCDocument  `json:"documents"` // view_url: fresh 15-min link
	BusinessProfile   *db.BusinessProfile `json:"business_profile,omitempty"`
}

// AdminGetKYCReview aggregates everything an admin needs to review a user's KYC.
func (s *KYCService) AdminGetKYCReview(ctx context.Context, userID uuid.UUID) (*AdminKYCReview, error) {
	q := db.New(s.pool)

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	review := &AdminKYCReview{
		UserID:            user.ID.String(),
		AccountType:       user.AccountType,
		KycStatus:         user.KycStatus,
		KycProviderStatus: user.KycProviderStatus,
		ManualOverride:    user.KycManualOverride,
		VerificationMode:  VerificationModeProvider,
		IdentityStatus:    IdentityNotStarted,
		Documents:         []AdminKYCDocument{},
	}
	if s.ManualMode() {
		review.VerificationMode = VerificationModeManual
	}
	if id, ierr := q.GetKYCIdentity(ctx, userID); ierr == nil {
		review.IdentityStatus = id.Status
	}

	// Intake (nil if never submitted).
	if intake, ierr := q.GetKYCIntake(ctx, userID); ierr == nil {
		review.IntakeCompleted = intake.Status == IntakeStatusSubmitted
		var cps []Counterparty
		if len(intake.Counterparties) > 0 {
			_ = json.Unmarshal(intake.Counterparties, &cps)
		}
		review.Intake = &AdminKYCIntakeView{
			Status:           intake.Status,
			LegalFirstName:   intake.LegalFirstName,
			LegalLastName:    intake.LegalLastName,
			DateOfBirth:      intake.DateOfBirth,
			Nationality:      intake.Nationality,
			BVN:              intake.Bvn,
			AddressLine1:     intake.AddressLine1,
			AddressLine2:     intake.AddressLine2,
			City:             intake.City,
			State:            intake.State,
			PostalCode:       intake.PostalCode,
			Country:          intake.Country,
			Occupation:       intake.Occupation,
			SourceOfFunds:    intake.SourceOfFunds,
			PurposeOfAccount: intake.PurposeOfAccount,
			IsImporter:       intake.IsImporter,
			Counterparties:   cps,
			ContactEmail:     intake.ContactEmail,
			ContactPhone:     intake.ContactPhone,
			SubmittedAt:      intake.SubmittedAt,
		}
	}

	// Uploaded documents.
	if docs, derr := q.GetKYCDocumentsByUserID(ctx, userID); derr == nil && docs != nil {
		review.Documents = s.adminDocuments(userID, docs)
	}

	// Business profile (KYB), if any.
	if user.AccountType == "business" {
		if bp, berr := q.GetBusinessProfileByUserID(ctx, userID); berr == nil {
			review.BusinessProfile = &bp
		}
	}

	return review, nil
}

// ptrOrNil returns nil for an empty string, else a pointer to it — so empty
// optional fields are stored as SQL NULL.
func ptrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// InitiateMetaMapVerification creates or returns an existing MetaMap applicant
// for the user. The mobile client uses the returned identity_access token with
// the MetaMap SDK to launch the verification flow.
func (s *KYCService) InitiateMetaMapVerification(ctx context.Context, userID uuid.UUID) (*MetaMapVerificationResult, error) {
	q := db.New(s.pool)

	// Return existing record if already initiated.
	existing, err := q.GetMetamapVerificationByUserID(ctx, userID)
	if err == nil {
		return &MetaMapVerificationResult{
			ApplicantID:    existing.ApplicantID,
			IdentityAccess: existing.IdentityAccess,
			FlowID:         existing.FlowID,
			Status:         existing.Status,
		}, nil
	}

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	emailStr := ""
	if user.Email != nil {
		emailStr = *user.Email
	}

	session, err := s.provider.Initiate(ctx, userID.String(), user.PhoneNumber, emailStr)
	if err != nil {
		return nil, fmt.Errorf("kyc %s initiate: %w", s.provider.Name(), err)
	}

	record, err := q.CreateMetamapVerification(ctx, db.CreateMetamapVerificationParams{
		UserID:         userID,
		ApplicantID:    session.ExternalID,
		FlowID:         session.FlowID,
		IdentityAccess: session.AccessToken,
	})
	if err != nil {
		s.logger.Error("store metamap verification", zap.Error(err))
	}

	return &MetaMapVerificationResult{
		ApplicantID:    record.ApplicantID,
		IdentityAccess: record.IdentityAccess,
		FlowID:         record.FlowID,
		Status:         record.Status,
	}, nil
}

// ErrMetaMapWebhookSignature is returned when a MetaMap delivery is not signed
// with METAMAP_WEBHOOK_SECRET.
var ErrMetaMapWebhookSignature = errors.New("invalid metamap webhook signature")

// VerifyMetaMapWebhook checks the X-Signature header (hex HMAC-SHA256 of the
// raw body keyed with METAMAP_WEBHOOK_SECRET). SECURITY: fails closed —
// returns ErrWebhookNotConfigured when no secret is set, so a forged event can
// never change a customer's KYC status.
func (s *KYCService) VerifyMetaMapWebhook(body []byte, headers http.Header) error {
	secret := s.cfg.MetaMap.WebhookSecret
	if secret == "" {
		s.logger.Error("metamap webhook rejected: METAMAP_WEBHOOK_SECRET is not set")
		return ErrWebhookNotConfigured
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	got := strings.TrimPrefix(strings.TrimSpace(headers.Get("X-Signature")), "sha256=")
	if !hmac.Equal([]byte(strings.ToLower(got)), []byte(expected)) {
		s.logger.Warn("metamap webhook signature verification failed")
		return ErrMetaMapWebhookSignature
	}
	return nil
}

// HandleMetaMapWebhook processes a verification result pushed by MetaMap.
// It updates the local status and, if approved, sets the user's KYC status to "approved".
func (s *KYCService) HandleMetaMapWebhook(ctx context.Context, payload metamap.WebhookPayload) error {
	q := db.New(s.pool)

	applicantID := metamap.ApplicantIDFromResource(payload.Resource)
	if applicantID == "" {
		return fmt.Errorf("metamap webhook: empty applicant id in resource %q", payload.Resource)
	}

	verification, err := q.GetMetamapVerificationByApplicantID(ctx, applicantID)
	if err != nil {
		return fmt.Errorf("metamap verification not found for applicant %s", applicantID)
	}

	// Map MetaMap eventName to our internal status.
	status := mapMetaMapEvent(payload.EventName)

	resultJSON, _ := json.Marshal(payload.Status)
	updated, err := q.UpdateMetamapVerificationStatus(ctx, db.UpdateMetamapVerificationStatusParams{
		ApplicantID: applicantID,
		Status:      status,
		ResultData:  resultJSON,
	})
	if err != nil {
		s.logger.Error("update metamap status", zap.Error(err))
	}

	s.logger.Info("metamap webhook processed",
		zap.String("applicant_id", applicantID),
		zap.String("event", payload.EventName),
		zap.String("status", updated.Status),
	)

	if status == "under_review" {
		s.notif.Create(ctx, CreateNotificationInput{
			UserID: verification.UserID,
			Type:   NotifKYCSubmitted,
			Title:  "Identity Verification Submitted",
			Body:   "Your documents are under review. We'll notify you once a decision is made.",
		})
	}

	// Promote user KYC status when MetaMap approves.
	if status == "approved" {
		if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{
			ID:        verification.UserID,
			KycStatus: "approved",
		}); err != nil {
			s.logger.Error("update user kyc status to approved", zap.Error(err))
		}
	}

	if status == "rejected" {
		if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{
			ID:        verification.UserID,
			KycStatus: "rejected",
		}); err != nil {
			s.logger.Error("update user kyc status to rejected", zap.Error(err))
		}
	}

	return nil
}

func mapMetaMapEvent(eventName string) string {
	switch eventName {
	case "verification_completed", "step_completed":
		return "under_review" // awaits admin approval
	case "verification_rejected", "step_rejected":
		return "rejected"
	case "verification_started", "step_started":
		return "processing"
	default:
		return "pending"
	}
}

// ─── Hybrid provider webhook (Sumsub etc.) ────────────────────────────────────

// HandleProviderWebhook processes a webhook from the configured KYC provider
// (Sumsub in production). It always records the provider's automated decision in
// kyc_provider_status, but only promotes the user's final kyc_status when an
// admin has NOT taken manual control. This is what makes KYC hybrid: the
// provider can auto-approve, yet an admin's approve/reject always has the final
// say and is never silently reverted by a later webhook.
func (s *KYCService) HandleProviderWebhook(ctx context.Context, body []byte, headers http.Header) error {
	event, err := s.provider.HandleWebhook(ctx, body, headers)
	if err != nil {
		// Log before returning. The HTTP layer deliberately answers 200 to every
		// delivery so the provider does not retry-storm, which means a rejected
		// webhook is otherwise completely silent — a wrong webhook secret or a
		// payload-shape change would look identical to a healthy endpoint from
		// both sides. This line is the only place that failure is observable.
		s.logger.Error("kyc provider webhook rejected",
			zap.String("provider", s.provider.Name()),
			zap.Int("body_bytes", len(body)),
			zap.Bool("had_signature_v2", headers.Get("X-Signature-V2") != ""),
			zap.Bool("had_signature", headers.Get("X-Signature") != ""),
			zap.Error(err),
		)
		return err
	}

	return s.applyProviderEvent(ctx, event)
}

// applyProviderEvent applies a normalised provider decision, whether it came
// from a webhook or from polling the provider's API.
func (s *KYCService) applyProviderEvent(ctx context.Context, event *kyc.VerificationEvent) error {
	// Idempotency. The INSERT itself is the check: event_id is the primary key,
	// so two concurrent retries cannot both claim the same delivery. Applying a
	// decision twice would re-send approval emails and re-trigger fiat account
	// provisioning.
	if event.EventID != "" {
		tag, insErr := s.pool.Exec(ctx,
			`INSERT INTO kyc_webhook_events (event_id, provider, session_id, vendor_data, status)
			 VALUES ($1, $2, $3, $4, $5) ON CONFLICT (event_id) DO NOTHING`,
			event.EventID, s.provider.Name(), event.ExternalID, event.UserID, event.Status)
		if insErr != nil {
			return fmt.Errorf("kyc webhook: record event %s: %w", event.EventID, insErr)
		}
		if tag.RowsAffected() == 0 {
			s.logger.Info("kyc webhook ignored — already processed",
				zap.String("event_id", event.EventID))
			return nil
		}
	}

	q := db.New(s.pool)

	userID, err := uuid.Parse(event.UserID)
	if err != nil {
		// Fallback: If event.UserID is an email address, lookup the user
		if strings.Contains(event.UserID, "@") {
			if u, uErr := q.GetUserByEmail(ctx, &event.UserID); uErr == nil {
				userID = u.ID
				err = nil
			}
		}
		if err != nil {
			return fmt.Errorf("kyc webhook: invalid user id %q: %w", event.UserID, err)
		}
	}

	// Record the provider's automated decision exactly as the provider reported
	// it. There is deliberately no per-provider coercion here: previously any
	// non-rejected Didit event was rewritten to "approved", so a session that had
	// merely started verified the user.
	// An empty canonical status means "in flight or unrecognised" (Not Started /
	// Expired / Abandoned). The identity sub-state below is still recorded so
	// GET /kyc/status stays accurate, but the final decision is left alone.
	providerStatus := event.Status
	if providerStatus != "" {
		if err := q.SetKycProviderStatus(ctx, db.SetKycProviderStatusParams{ID: userID, KycProviderStatus: &providerStatus}); err != nil {
			s.logger.Error("record kyc provider status", zap.Error(err))
		}
	}

	// Record the identity (Sumsub) sub-state + retry context so GET /kyc/status
	// can report a precise stage. Independent of the admin-override on the final
	// kyc_status below.
	if event.IdentityStatus != "" {
		var applicantID, reviewAnswer, rejectType, moderation *string
		if event.ExternalID != "" {
			applicantID = &event.ExternalID
		}
		if event.ReviewAnswer != "" {
			reviewAnswer = &event.ReviewAnswer
		}
		if event.RejectType != "" {
			rejectType = &event.RejectType
		}
		if event.ModerationComment != "" {
			moderation = &event.ModerationComment
		}
		var rejectLabelsJSON []byte
		if len(event.RejectLabels) > 0 {
			rejectLabelsJSON, _ = json.Marshal(event.RejectLabels)
		}
		if err := q.UpsertKYCIdentityFromWebhook(ctx, db.UpsertKYCIdentityFromWebhookParams{
			UserID:            userID,
			Status:            event.IdentityStatus,
			ApplicantID:       applicantID,
			ReviewAnswer:      reviewAnswer,
			RejectLabels:      rejectLabelsJSON,
			RejectType:        rejectType,
			ModerationComment: moderation,
		}); err != nil {
			s.logger.Error("record kyc identity from webhook", zap.Error(err))
		}
	}

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return fmt.Errorf("kyc webhook: user %s not found", userID)
	}

	// Admin manual override wins — record the provider's opinion but do not
	// change the final decision.
	if user.KycManualOverride {
		s.logger.Info("kyc provider webhook ignored — admin manual override active",
			zap.String("user_id", userID.String()),
			zap.String("provider_status", providerStatus),
			zap.String("final_status", user.KycStatus),
		)
		return nil
	}

	s.logger.Info("kyc provider webhook processed",
		zap.String("user_id", userID.String()),
		zap.String("provider", s.provider.Name()),
		zap.String("status", providerStatus),
	)

	switch providerStatus {
	case "approved":
		if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{ID: userID, KycStatus: "approved"}); err != nil {
			return fmt.Errorf("promote kyc approved: %w", err)
		}
		s.notifyKYCApproved(ctx, user)
	case "rejected":
		if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{ID: userID, KycStatus: "rejected"}); err != nil {
			return fmt.Errorf("set kyc rejected: %w", err)
		}
		s.notifyKYCRejected(ctx, user, "Your verification was not approved by our identity provider.")
	case "under_review", "processing":
		if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{ID: userID, KycStatus: providerStatus}); err != nil {
			s.logger.Error("update kyc status", zap.Error(err))
		}
		if providerStatus == "under_review" {
			s.notif.Create(ctx, CreateNotificationInput{
				UserID: userID,
				Type:   NotifKYCSubmitted,
				Title:  "Identity Verification Submitted",
				Body:   "Your documents are under review. We'll notify you once a decision is made.",
			})
		}
	}
	return nil
}

// notifyKYCApproved sends the approval email + notification.
func (s *KYCService) notifyKYCApproved(ctx context.Context, user db.User) {
	if user.Email != nil {
		go func() {
			subj, html := email.KYCApproved(*user.Email, user.FirstName)
			if err := s.emailClient.Send(*user.Email, subj, html); err != nil {
				s.logger.Error("send kyc approved email", zap.Error(err))
			}
		}()
	}
	s.notif.Create(ctx, CreateNotificationInput{
		UserID: user.ID,
		Type:   NotifKYCApproved,
		Title:  "Identity Verified ✓",
		Body:   "Your identity has been verified. You now have full access to transfers and your accounts.",
	})

	// Provision fiat accounts (Nilos EUR/GBP + Nomba NGN) now that KYC is approved.
	go s.provisionFiatAccounts(context.Background(), user)
}

// notifyKYCRejected sends the rejection email + notification.
func (s *KYCService) notifyKYCRejected(ctx context.Context, user db.User, reason string) {
	if user.Email != nil {
		go func() {
			subj, html := email.KYCRejected(*user.Email, user.FirstName, reason)
			if err := s.emailClient.Send(*user.Email, subj, html); err != nil {
				s.logger.Error("send kyc rejected email", zap.Error(err))
			}
		}()
	}
	s.notif.Create(ctx, CreateNotificationInput{
		UserID:   user.ID,
		Type:     NotifKYCRejected,
		Title:    "Identity Verification Unsuccessful",
		Body:     fmt.Sprintf("Your verification was not approved: %s. Please resubmit your documents.", reason),
		Metadata: map[string]string{"reason": reason},
	})
}

// ─── Admin KYC Management ─────────────────────────────────────────────────────

func (s *KYCService) ListPendingKYC(ctx context.Context) ([]db.UserFull, error) {
	q := db.New(s.pool)
	return q.ListUsersAwaitingKYCReview(ctx)
}

// AdminApproveKYC sets kyc_status to "approved", logs the admin action, and
// notifies the user by email. Account financial features unlock immediately.
func (s *KYCService) AdminApproveKYC(ctx context.Context, userID, adminID uuid.UUID) error {
	q := db.New(s.pool)

	if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{
		ID:        userID,
		KycStatus: "approved",
	}); err != nil {
		return fmt.Errorf("approve kyc: %w", err)
	}

	// Take manual control so a later provider webhook cannot revert this.
	if err := q.SetKycManualOverride(ctx, db.SetKycManualOverrideParams{ID: userID, KycManualOverride: true}); err != nil {
		s.logger.Error("set kyc manual override", zap.Error(err))
	}
	s.markManualDecision(ctx, q, userID, true, "")

	if _, err := q.RecordKycAdminAction(ctx, db.RecordKycAdminActionParams{
		UserID:  userID,
		AdminID: adminID,
		Action:  "approved",
	}); err != nil {
		s.logger.Error("record kyc admin action", zap.Error(err))
	}

	user, err := q.GetUserByID(ctx, userID)
	if err == nil && user.Email != nil {
		go func() {
			subj, html := email.KYCApproved(*user.Email, user.FirstName)
			if err := s.emailClient.Send(*user.Email, subj, html); err != nil {
				s.logger.Error("send kyc approved email", zap.Error(err))
			}
		}()
	}

	s.notif.Create(ctx, CreateNotificationInput{
		UserID: userID,
		Type:   NotifKYCApproved,
		Title:  "Identity Verified ✓",
		Body:   "Your identity has been verified. You now have full access to transfers and your accounts.",
	})

	s.logger.Info("kyc approved by admin", zap.String("user_id", userID.String()), zap.String("admin_id", adminID.String()))

	// Provision fiat accounts (Nilos EUR/GBP + Nomba NGN) now that KYC is approved.
	go s.provisionFiatAccounts(context.Background(), user)

	return nil
}

// AdminRejectKYC sets kyc_status to "rejected", logs the admin action, and
// notifies the user with the rejection reason.
func (s *KYCService) AdminRejectKYC(ctx context.Context, userID, adminID uuid.UUID, reason string) error {
	q := db.New(s.pool)

	if _, err := q.UpdateUserKYCStatus(ctx, db.UpdateUserKYCStatusParams{
		ID:        userID,
		KycStatus: "rejected",
	}); err != nil {
		return fmt.Errorf("reject kyc: %w", err)
	}

	// Take manual control so a later provider webhook cannot revert this.
	if err := q.SetKycManualOverride(ctx, db.SetKycManualOverrideParams{ID: userID, KycManualOverride: true}); err != nil {
		s.logger.Error("set kyc manual override", zap.Error(err))
	}
	// Manual mode: the customer may correct and resubmit their file.
	s.markManualDecision(ctx, q, userID, false, reason)

	reasonPtr := &reason
	if _, err := q.RecordKycAdminAction(ctx, db.RecordKycAdminActionParams{
		UserID:  userID,
		AdminID: adminID,
		Action:  "rejected",
		Reason:  reasonPtr,
	}); err != nil {
		s.logger.Error("record kyc admin action", zap.Error(err))
	}

	user, err := q.GetUserByID(ctx, userID)
	if err == nil && user.Email != nil {
		go func() {
			subj, html := email.KYCRejected(*user.Email, user.FirstName, reason)
			if err := s.emailClient.Send(*user.Email, subj, html); err != nil {
				s.logger.Error("send kyc rejected email", zap.Error(err))
			}
		}()
	}

	s.notif.Create(ctx, CreateNotificationInput{
		UserID:   userID,
		Type:     NotifKYCRejected,
		Title:    "Identity Verification Unsuccessful",
		Body:     fmt.Sprintf("Your verification was not approved: %s. Please resubmit your documents.", reason),
		Metadata: map[string]string{"reason": reason},
	})

	s.logger.Info("kyc rejected by admin", zap.String("user_id", userID.String()), zap.String("reason", reason))
	return nil
}

// AdminReleaseKYCToProvider clears the manual-override flag, handing the KYC
// decision back to the automated provider. The next provider webhook will once
// again be allowed to set the final status.
func (s *KYCService) AdminReleaseKYCToProvider(ctx context.Context, userID, adminID uuid.UUID) error {
	q := db.New(s.pool)
	if err := q.SetKycManualOverride(ctx, db.SetKycManualOverrideParams{ID: userID, KycManualOverride: false}); err != nil {
		return fmt.Errorf("release kyc override: %w", err)
	}
	if _, err := q.RecordKycAdminAction(ctx, db.RecordKycAdminActionParams{
		UserID:  userID,
		AdminID: adminID,
		Action:  "released_to_provider",
	}); err != nil {
		s.logger.Error("record kyc admin action", zap.Error(err))
	}
	s.logger.Info("kyc control released to provider", zap.String("user_id", userID.String()), zap.String("admin_id", adminID.String()))
	return nil
}

// ─── Fiat Account Provisioning ────────────────────────────────────────────────

// provisionFiatAccounts attaches real bank details to the user's fiat accounts
// once KYC is approved, dispatching per currency to the right provider:
//   - EUR → Nilos SEPA  (IBAN / BIC)
//   - GBP → Nilos FPS   (sort code / UK account number)
//   - USD → Nilos SWIFT (IBAN / BIC / account number)
//   - NGN → Nomba virtual account (real NGN bank account number)
//
// It is idempotent per account: an account that already carries provider details
// is skipped. Every customer gets an NGN account regardless of their country, so
// this runs for all users.
func (s *KYCService) provisionFiatAccounts(ctx context.Context, user db.User) map[string]string {
	results := map[string]string{}
	q := db.New(s.pool)
	accounts, err := q.GetAccountsByUserID(ctx, user.ID)
	if err != nil {
		s.logger.Error("failed to get user accounts for fiat provisioning", zap.Error(err))
		return results
	}

	for _, acc := range accounts {
		switch acc.Currency {
		case "EUR", "GBP", "USD":
			results[acc.Currency] = s.provisionNilosAccount(ctx, user, acc)
		case "NGN":
			results[acc.Currency] = s.provisionNombaNGN(ctx, user, acc)
		}
	}
	return results
}

// ReprovisionFiat re-runs fiat account provisioning for a single user on demand.
// Provisioning normally runs fire-and-forget when KYC is approved; there is no
// automatic retry, so a provider failure at that moment leaves the customer
// without the account permanently. This lets an admin backfill/retry it (e.g.
// after a provider outage or a credentials fix) without the user re-doing KYC.
// Returns a per-currency status map: "provisioned" | "already provisioned" |
// "skipped: ..." | "error: ...".
func (s *KYCService) ReprovisionFiat(ctx context.Context, userID uuid.UUID) (map[string]string, error) {
	q := db.New(s.pool)
	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	return s.provisionFiatAccounts(ctx, user), nil
}

// provisionNilosAccount provisions a Nilos SEPA/FPS/SWIFT virtual account for a
// single EUR, GBP or USD account (idempotent — skips accounts already linked to
// Nilos).
func (s *KYCService) provisionNilosAccount(ctx context.Context, user db.User, acc db.Account) string {
	if s.nilosClient == nil {
		return "skipped: nilos not configured"
	}
	if acc.NilosAccountID != nil {
		return "already provisioned"
	}

	var rail string
	switch acc.Currency {
	case "EUR":
		rail = nilos.RailSEPA
	case "GBP":
		rail = nilos.RailFPS
	case "USD":
		rail = nilos.RailSWIFT
	default:
		return "skipped: unsupported currency"
	}

	q := db.New(s.pool)
	accountName := fmt.Sprintf("DigitalFX %s %s %s", user.FirstName, user.LastName, acc.Currency)
	nilosAcc, err := s.nilosClient.CreateAccount(ctx, nilos.CreateAccountRequest{Name: accountName, Rail: rail})
	if err != nil {
		s.logger.Error("failed to provision nilos account",
			zap.String("user_id", user.ID.String()), zap.String("currency", acc.Currency), zap.Error(err))
		return "error: " + err.Error()
	}

	var iban, bic, sortCode, accountNumberUK *string
	switch rail {
	case nilos.RailSEPA:
		if val := nilosAcc.DetailString("iban"); val != "" {
			iban = &val
		}
		if val := nilosAcc.DetailString("bic"); val != "" {
			bic = &val
		}
	case nilos.RailFPS:
		if val := nilosAcc.DetailString("accountNumber"); val != "" {
			accountNumberUK = &val
		}
		if val := nilosAcc.DetailString("sortCode"); val != "" {
			sortCode = &val
		}
	case nilos.RailSWIFT:
		// A USD SWIFT account exposes an IBAN + BIC (SWIFT code); some issuers also
		// return a plain account number. Capture whatever is present.
		if val := nilosAcc.DetailString("iban"); val != "" {
			iban = &val
		}
		if val := nilosAcc.DetailString("bic"); val != "" {
			bic = &val
		}
		if accountNumberUK == nil {
			if val := nilosAcc.DetailString("accountNumber"); val != "" {
				accountNumberUK = &val
			}
		}
	}

	if err := q.UpdateNilosAccountDetails(ctx, db.UpdateNilosAccountDetailsParams{
		ID:              acc.ID,
		NilosAccountID:  &nilosAcc.ID,
		Iban:            iban,
		Bic:             bic,
		SortCode:        sortCode,
		AccountNumberUk: accountNumberUK,
	}); err != nil {
		s.logger.Error("failed to save nilos account details",
			zap.String("user_id", user.ID.String()), zap.String("currency", acc.Currency), zap.Error(err))
		return "error: saving details: " + err.Error()
	}
	s.logger.Info("provisioned nilos virtual account",
		zap.String("user_id", user.ID.String()), zap.String("currency", acc.Currency), zap.String("nilos_id", nilosAcc.ID))
	return "provisioned"
}

// provisionNombaNGN provisions a real NGN virtual bank account via Nomba for the
// user's NGN account (idempotent — skips if already provisioned). It is ONLY
// provisioned when the user supplied a BVN at signup; without a BVN the customer
// simply does not get a Nigerian account.
func (s *KYCService) provisionNombaNGN(ctx context.Context, user db.User, acc db.Account) string {
	if s.nombaClient == nil || !s.nombaClient.Configured() {
		s.logger.Warn("nomba not configured, skipping NGN virtual account", zap.String("user_id", user.ID.String()))
		return "skipped: nomba not configured"
	}
	if acc.NombaAccountRef != nil {
		return "already provisioned"
	}
	// No BVN → no Nigerian account (BVN is required by Nomba/CBN for a NGN account
	// and is only collected, optionally, at signup).
	if user.Bvn == nil || *user.Bvn == "" {
		s.logger.Info("no BVN on file — skipping NGN account provisioning", zap.String("user_id", user.ID.String()))
		return "skipped: no BVN on file"
	}

	q := db.New(s.pool)

	// accountRef must be 16-64 chars and stable/unique per virtual account.
	accountRef := "digitalfx-ngn-" + user.ID.String()

	// accountName (holder name) must be 8-64 chars; pad with a prefix if the raw
	// name is too short for Nomba's minimum.
	accountName := strings.TrimSpace(fmt.Sprintf("%s %s", user.FirstName, user.LastName))
	if len(accountName) < 8 {
		accountName = "DigitalFX " + accountName
	}

	req := nomba.CreateVirtualAccountRequest{AccountRef: accountRef, AccountName: accountName, BVN: *user.Bvn}

	va, err := s.nombaClient.CreateVirtualAccount(ctx, req)
	if err != nil {
		s.logger.Error("failed to provision nomba NGN account",
			zap.String("user_id", user.ID.String()), zap.Error(err))
		return "error: " + err.Error()
	}

	ref := va.AccountRef
	if ref == "" {
		ref = accountRef
	}
	holderID := &va.AccountHolderID
	bankName := &va.BankName
	acctNo := &va.BankAccountNumber
	acctName := &va.BankAccountName
	if err := q.UpdateNombaAccountDetails(ctx, db.UpdateNombaAccountDetailsParams{
		ID:                     acc.ID,
		NombaAccountRef:        &ref,
		NombaAccountHolderID:   holderID,
		NombaBankName:          bankName,
		NombaBankAccountNumber: acctNo,
		NombaBankAccountName:   acctName,
	}); err != nil {
		s.logger.Error("failed to save nomba NGN account details",
			zap.String("user_id", user.ID.String()), zap.Error(err))
		return "error: saving details: " + err.Error()
	}
	s.logger.Info("provisioned nomba NGN virtual account",
		zap.String("user_id", user.ID.String()),
		zap.String("bank", va.BankName),
		zap.String("account_number", va.BankAccountNumber))
	return "provisioned"
}

// ─── Decision polling (local dev / lost webhooks) ────────────────────────────

// rememberSession stores the provider session id so its decision can be
// pulled later. Runs after MarkKYCIdentityStarted has created the row.
func (s *KYCService) rememberSession(ctx context.Context, userID uuid.UUID, externalID string) {
	if externalID == "" {
		return
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE kyc_identity SET applicant_id = $2, updated_at = now() WHERE user_id = $1`,
		userID, externalID); err != nil {
		s.logger.Error("remember kyc session", zap.Error(err))
	}
}

// SyncProviderDecisions pulls the decision of every verification still in
// flight and applies it through the same path as a webhook.
func (s *KYCService) SyncProviderDecisions(ctx context.Context) {
	poller, ok := s.provider.(kyc.DecisionPoller)
	if !ok || s.ManualMode() {
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT ki.applicant_id
		FROM kyc_identity ki JOIN users u ON u.id = ki.user_id
		WHERE ki.applicant_id IS NOT NULL
		  AND ki.status IN ('in_progress', 'in_review', 'resubmit')
		  AND u.kyc_status NOT IN ('approved', 'rejected')
		  AND NOT u.kyc_manual_override
		  AND ki.updated_at > now() - interval '7 days'`)
	if err != nil {
		s.logger.Error("kyc poll: list pending sessions", zap.Error(err))
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()

	for _, id := range ids {
		event, err := poller.PollDecision(ctx, id)
		if err != nil {
			s.logger.Warn("kyc poll: fetch decision", zap.String("session_id", id), zap.Error(err))
			continue
		}
		// No decision yet (Not Started / Abandoned / Expired): nothing to apply.
		// Applying it would downgrade the identity row out of the poll set and
		// we would never see the decision when it finally arrives.
		if event.Status == "" {
			continue
		}
		if err := s.applyProviderEvent(ctx, event); err != nil {
			s.logger.Error("kyc poll: apply decision", zap.String("session_id", id), zap.Error(err))
		}
	}
}

// RunDecisionPoller calls SyncProviderDecisions every interval until ctx ends.
func (s *KYCService) RunDecisionPoller(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	if _, ok := s.provider.(kyc.DecisionPoller); !ok || s.ManualMode() {
		return
	}
	s.logger.Info("kyc decision poller started", zap.String("provider", s.provider.Name()), zap.Duration("interval", interval))
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.SyncProviderDecisions(ctx)
		}
	}
}
