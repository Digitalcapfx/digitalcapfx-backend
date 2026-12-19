package hub2

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// VerifySignature validates the HMAC-SHA256 signature that HUB2 sends in the
// X-Hub2-Signature header for every webhook delivery.
// Expected format: "sha256=<lowercase-hex>"
func VerifySignature(payload []byte, signatureHeader, secret string) bool {
	// SECURITY: an empty key would let anyone compute a "valid" HMAC.
	if secret == "" {
		return false
	}
	const prefix = "sha256="
	if len(signatureHeader) <= len(prefix) || signatureHeader[:len(prefix)] != prefix {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(signatureHeader[len(prefix):]), []byte(expected))
}

// Client wraps the HUB2 API for XAF/XOF Mobile Money collection and disbursement.
// Docs: https://docs.hub2.io
type Client struct {
	baseURL    string
	apiKey     string
	secretKey  string
	mode       string // sandbox | production
	httpClient *http.Client
}

func NewClient(baseURL, apiKey, secretKey, mode string) *Client {
	return &Client{
		baseURL:   baseURL,
		apiKey:    apiKey,
		secretKey: secretKey,
		mode:      mode,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// ── Request / Response types ─────────────────────────────────────────────────

type CollectRequest struct {
	Amount      float64 `json:"amount"`
	Currency    string  `json:"currency"`  // XAF | XOF
	Phone       string  `json:"phone"`
	Operator    string  `json:"operator"`  // Orange | MTN | Wave | Moov | Airtel
	Description string  `json:"description,omitempty"`
	CallbackURL string  `json:"callbackUrl,omitempty"`
}

type CollectResponse struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

type DisburseRequest struct {
	Amount      float64 `json:"amount"`
	Currency    string  `json:"currency"`
	Phone       string  `json:"phone"`
	Operator    string  `json:"operator"`
	Description string  `json:"description,omitempty"`
}

type DisburseResponse struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

// WebhookPayload is the body HUB2 POSTs to our /webhooks/hub2 endpoint.
// HUB2 signs the raw body with HMAC-SHA256 and sends the signature in
// the X-Hub2-Signature header as "sha256=<hex>".
type WebhookPayload struct {
	Reference string  `json:"reference"`
	// Status values: SUCCESSFUL | FAILED | CANCELLED | PENDING
	Status   string  `json:"status"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"` // XAF | XOF
	Phone    string  `json:"phone"`    // E.164 — the payer's number
	// Type distinguishes collection (deposit) from disbursement (withdrawal).
	Type string `json:"type"` // COLLECTION | DISBURSEMENT
}

// ── Methods ──────────────────────────────────────────────────────────────────

// Collect initiates a Mobile Money payment request (pull from customer).
func (c *Client) Collect(ctx context.Context, req CollectRequest) (*CollectResponse, error) {
	var resp CollectResponse
	if err := c.post(ctx, "/v1/payment-requests", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Disburse sends money to a Mobile Money account (push to customer).
func (c *Client) Disburse(ctx context.Context, req DisburseRequest) (*DisburseResponse, error) {
	var resp DisburseResponse
	if err := c.post(ctx, "/v1/disbursements", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetStatus checks the current status of a payment by reference.
func (c *Client) GetStatus(ctx context.Context, reference string) (string, error) {
	var resp struct {
		Status string `json:"status"`
	}
	if err := c.get(ctx, fmt.Sprintf("/v1/payment-requests/%s", reference), &resp); err != nil {
		return "", err
	}
	return resp.Status, nil
}

// ── VAS (Value Added Services) Mocks ─────────────────────────────────────────

type PurchaseAirtimeRequest struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
	Phone    string  `json:"phone"`
	Operator string  `json:"operator"` // MTN, Orange, etc.
}

type PurchaseAirtimeResponse struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

func (c *Client) PurchaseAirtime(ctx context.Context, req PurchaseAirtimeRequest) (*PurchaseAirtimeResponse, error) {
	// MOCK: This simulates calling Hub2's VAS airtime endpoint.
	// In reality we would call c.post(ctx, "/v1/vas/airtime", ...)
	time.Sleep(500 * time.Millisecond) // Simulate network delay
	return &PurchaseAirtimeResponse{
		Reference: fmt.Sprintf("HUB2-VAS-%d", time.Now().UnixNano()),
		Status:    "SUCCESSFUL",
	}, nil
}

type PurchaseDataRequest struct {
	BundleID string `json:"bundleId"`
	Phone    string `json:"phone"`
	Operator string `json:"operator"`
}

type PurchaseDataResponse struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

func (c *Client) PurchaseData(ctx context.Context, req PurchaseDataRequest) (*PurchaseDataResponse, error) {
	time.Sleep(500 * time.Millisecond)
	return &PurchaseDataResponse{
		Reference: fmt.Sprintf("HUB2-VAS-%d", time.Now().UnixNano()),
		Status:    "SUCCESSFUL",
	}, nil
}

type PayBillRequest struct {
	BillerID      string  `json:"billerId"` // ENEO, CIE, etc.
	AccountNumber string  `json:"accountNumber"`
	Amount        float64 `json:"amount"`
}

type PayBillResponse struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

func (c *Client) PayBill(ctx context.Context, req PayBillRequest) (*PayBillResponse, error) {
	time.Sleep(500 * time.Millisecond)
	return &PayBillResponse{
		Reference: fmt.Sprintf("HUB2-VAS-%d", time.Now().UnixNano()),
		Status:    "SUCCESSFUL",
	}, nil
}

// ── HTTP helpers ─────────────────────────────────────────────────────────────

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("x-mode", c.mode)
	return c.do(req, out)
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("x-mode", c.mode)
	return c.do(req, out)
}

func (c *Client) do(req *http.Request, out any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var errBody map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		return fmt.Errorf("hub2 api %d: %v", resp.StatusCode, errBody)
	}

	return json.NewDecoder(resp.Body).Decode(out)
}
