package api

import (
	"net/http"

	"github.com/rachfinance/digitalfx/internal/pkg/response"
)

// cryptoGate blocks the crypto services (on-chain wallets, stablecoins, swaps)
// when they are disabled: they fall outside the scope of a payment institution
// licensed by the BCEAO. The answer is a neutral 404 that does not describe
// the hidden service.
func cryptoGate(enabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if enabled {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			response.JSON(w, http.StatusNotFound, response.Envelope{
				Success: false,
				Error:   &response.Error{Code: "FEATURE_UNAVAILABLE", Message: "this service is not available"},
			})
		})
	}
}
