package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

func New(apiKey, baseURL string) *Client {
	if baseURL == "" {
		if strings.HasPrefix(apiKey, "creem_test_") {
			baseURL = "https://test-api.creem.io"
		} else {
			baseURL = "https://api.creem.io"
		}
	}
	return &Client{
		apiKey:  apiKey,
		baseURL: baseURL,
		http:    &http.Client{Timeout: 10 * time.Second},
	}
}

type checkoutRequest struct {
	ProductID  string            `json:"product_id"`
	SuccessURL string            `json:"success_url"`
	Metadata   map[string]string `json:"metadata"`
}

type checkoutResponse struct {
	CheckoutURL string `json:"checkout_url"`
}

func (c *Client) CreateCheckout(ctx context.Context, productID, userID, successURL string) (string, error) {
	return c.CreateCheckoutWithMetadata(ctx, productID, successURL, map[string]string{"userId": userID})
}

func (c *Client) CreateCheckoutWithMetadata(ctx context.Context, productID, successURL string, metadata map[string]string) (string, error) {
	body, err := json.Marshal(checkoutRequest{
		ProductID:  productID,
		SuccessURL: successURL,
		Metadata:   metadata,
	})
	if err != nil {
		return "", fmt.Errorf("marshal checkout request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/checkouts", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create checkout request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("checkout request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("creem checkout returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result checkoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode checkout response: %w", err)
	}
	return result.CheckoutURL, nil
}

type SubscriptionInfo struct {
	ID               string   `json:"id"`
	Status           string   `json:"status"`
	CurrentPeriodEnd string   `json:"current_period_end"`
	Customer         Customer `json:"customer"`
}

type Customer struct {
	ID        string `json:"id"`
	PortalURL string `json:"portal_url"`
	// Email is where Creem sends receipts and invoices.
	Email string `json:"email"`
}

// UnmarshalJSON accepts both forms Creem documents for a subscription's
// customer: the expanded object, or just its ID.
func (c *Customer) UnmarshalJSON(data []byte) error {
	var id string
	if json.Unmarshal(data, &id) == nil {
		*c = Customer{ID: id}
		return nil
	}
	type expanded Customer
	return json.Unmarshal(data, (*expanded)(c))
}

// GetCustomerEmail returns where Creem currently sends the customer's receipts
// and invoices.
func (c *Client) GetCustomerEmail(ctx context.Context, customerID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/customers?customer_id="+url.QueryEscape(customerID), nil)
	if err != nil {
		return "", fmt.Errorf("create customer request: %w", err)
	}
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("customer request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("creem customer returned %d: %s", resp.StatusCode, string(respBody))
	}

	var customer Customer
	if err := json.NewDecoder(resp.Body).Decode(&customer); err != nil {
		return "", fmt.Errorf("decode customer response: %w", err)
	}
	return customer.Email, nil
}

var (
	// ErrEmailTaken means another Creem customer in the store already uses the email.
	ErrEmailTaken = errors.New("email already used by another customer")
	// ErrEmailRejected means Creem refused the address itself.
	ErrEmailRejected = errors.New("email rejected by creem")
)

type updateCustomerRequest struct {
	CustomerID string `json:"customer_id"`
	Email      string `json:"email"`
}

// UpdateCustomerEmail changes where Creem sends receipts and invoices, and
// which address can sign in to its customer portal. It returns the email as
// Creem stored it (lowercased).
func (c *Client) UpdateCustomerEmail(ctx context.Context, customerID, email string) (string, error) {
	body, err := json.Marshal(updateCustomerRequest{CustomerID: customerID, Email: email})
	if err != nil {
		return "", fmt.Errorf("marshal customer update: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.baseURL+"/v1/customers", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create customer update request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("customer update request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusConflict:
		return "", ErrEmailTaken
	case http.StatusBadRequest:
		return "", ErrEmailRejected
	}
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("creem customer update returned %d: %s", resp.StatusCode, string(respBody))
	}

	var updated Customer
	if err := json.NewDecoder(resp.Body).Decode(&updated); err != nil {
		return "", fmt.Errorf("decode customer update response: %w", err)
	}
	return updated.Email, nil
}

func (c *Client) GetSubscription(ctx context.Context, subscriptionID string) (*SubscriptionInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/subscriptions?subscription_id="+subscriptionID, nil)
	if err != nil {
		return nil, fmt.Errorf("create subscription request: %w", err)
	}
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("subscription request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("creem subscription returned %d: %s", resp.StatusCode, string(respBody))
	}

	var info SubscriptionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decode subscription response: %w", err)
	}
	return &info, nil
}

type upgradeRequest struct {
	ProductID      string `json:"product_id"`
	UpdateBehavior string `json:"update_behavior"`
}

func (c *Client) UpgradeSubscription(ctx context.Context, subscriptionID, productID string) (*SubscriptionInfo, error) {
	body, err := json.Marshal(upgradeRequest{
		ProductID:      productID,
		UpdateBehavior: "proration-charge-immediately",
	})
	if err != nil {
		return nil, fmt.Errorf("marshal upgrade request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/subscriptions/"+subscriptionID+"/upgrade", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create upgrade request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upgrade request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("creem upgrade returned %d: %s", resp.StatusCode, string(respBody))
	}

	var info SubscriptionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decode upgrade response: %w", err)
	}
	return &info, nil
}

func (c *Client) CancelSubscription(ctx context.Context, subscriptionID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/subscriptions/"+subscriptionID+"/cancel", nil)
	if err != nil {
		return fmt.Errorf("create cancel request: %w", err)
	}
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cancel request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(respBody), "already canceled") {
			return nil
		}
		return fmt.Errorf("creem cancel returned %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}
