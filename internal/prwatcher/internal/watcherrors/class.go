package watcherrors

import (
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyerrors"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

// Class also recognizes errors from Herdr for the watcher and its sweeps.
func Class(err error) string {
	var h *herdr.Error
	if errors.As(err, &h) {
		return h.Class
	}
	return ResolutionClass(err)
}

// ResolutionClass classifies native store errors and typed review errors at the
// resolution command's outer boundary.
func ResolutionClass(err error) string {
	var typed *reviewprotocol.Error
	if errors.As(err, &typed) {
		return typed.Class
	}
	var identity *store.IdentityError
	if errors.As(err, &identity) {
		return string(reviewprotocol.ClassConfigError)
	}
	var connect *pgconn.ConnectError
	var network net.Error
	if errors.As(err, &connect) || errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return string(reviewprotocol.ClassOperationalError)
	}
	var parse *pgconn.ParseConfigError
	if errors.As(err, &parse) {
		return string(reviewprotocol.ClassProgrammingError)
	}
	var postgres *pgconn.PgError
	if errors.As(err, &postgres) {
		if class := pyerrors.PostgresClasses[postgres.Code]; class != "" {
			return class
		}
		// psycopg.errors.get_base_exception fallback for extension SQLSTATEs.
		if len(postgres.Code) >= 2 {
			switch postgres.Code[:2] {
			case "08", "27", "28", "2F", "38", "39", "3B", "40", "53", "54", "55", "57", "58":
				return string(reviewprotocol.ClassOperationalError)
			case "0A":
				return string(reviewprotocol.ClassNotSupportedError)
			case "10", "20", "21", "26", "34", "3D", "3F", "42", "44":
				return string(reviewprotocol.ClassProgrammingError)
			case "22":
				return string(reviewprotocol.ClassDataError)
			case "23":
				return string(reviewprotocol.ClassIntegrityError)
			case "24", "25", "2B", "2D":
				return string(reviewprotocol.ClassInternalError)
			}
			switch postgres.Code[0] {
			case 'F', 'H':
				return string(reviewprotocol.ClassOperationalError)
			case 'P':
				return string(reviewprotocol.ClassProgrammingError)
			case 'X':
				return string(reviewprotocol.ClassInternalError)
			}
		}
		return string(reviewprotocol.ClassDatabaseError)
	}
	// pgconn's private connection-state and I/O errors implement this marker.
	// It identifies the driver failure here; the command never retries it.
	var driver interface{ SafeToRetry() bool }
	if errors.As(err, &driver) {
		return string(reviewprotocol.ClassOperationalError)
	}
	return fmt.Sprintf("%T", err)
}
