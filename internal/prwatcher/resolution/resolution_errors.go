package resolution

import (
	"errors"

	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

// Driver errors can contain DSNs, SQL values, or unredacted server diagnostics.
func resolutionErrorDetail(err error) string {
	var detail *reviewprotocol.Error
	var identity *store.IdentityError
	switch {
	case errors.As(err, &detail):
		return detail.Message
	case errors.As(err, &identity):
		return identity.Reason
	default:
		return "review-comment resolution failed"
	}
}
