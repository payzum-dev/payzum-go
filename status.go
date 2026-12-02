package payzum

// Status is one canonical payment status, mapped from the two vocabularies the
// API uses.
//
// The merchant surface emits five values and the buyer surface emits six, with
// no name in common. Without a single type every integrator invents their own
// mapping, and the interesting cases are exactly where they get it wrong.
type Status string

// The five canonical statuses.
const (
	StatusWaiting       Status = "waiting"
	StatusPartiallyPaid Status = "partially_paid"
	StatusFinished      Status = "finished"
	StatusExpired       Status = "expired"
	StatusFailed        Status = "failed"
)

var statuses = [...]Status{StatusWaiting, StatusPartiallyPaid, StatusFinished, StatusExpired, StatusFailed}

// Statuses lists the canonical set. A copy, so a caller cannot change the SDK's
// validation by mutating it.
func Statuses() []Status {
	out := make([]Status, len(statuses))
	copy(out, statuses[:])
	return out
}

// FromMerchant maps `payment_status` from the merchant surface.
//
// Only these five ever appear. `unconfirmed` does not exist — older docs listed
// it. `overpaid` arrives as finished and `cancelled` as failed.
func FromMerchant(value string) (Status, error) {
	candidate := Status(value)
	for _, known := range statuses {
		if candidate == known {
			return candidate, nil
		}
	}

	return "", &UnknownStatusError{Surface: "merchant", Value: value}
}

// FromBuyer maps `status` from the buyer surface
// (GET /v1/invoices/{id}/status).
//
// `overpaid` collapses to finished and `cancelled` to failed, so both surfaces
// produce the same canonical value for the same invoice.
func FromBuyer(value string) (Status, error) {
	switch value {
	case "pending":
		return StatusWaiting, nil
	case "partial":
		return StatusPartiallyPaid, nil
	case "paid", "overpaid":
		return StatusFinished, nil
	case "expired":
		return StatusExpired, nil
	case "cancelled":
		return StatusFailed, nil
	default:
		return "", &UnknownStatusError{Surface: "buyer", Value: value}
	}
}

// IsTerminal reports that no further transitions happen from here.
func (s Status) IsTerminal() bool {
	switch s {
	case StatusFinished, StatusExpired, StatusFailed:
		return true
	default:
		return false
	}
}

// IsPaid reports that the invoice was paid in full and is safe to fulfil.
func (s Status) IsPaid() bool {
	return s == StatusFinished
}

func (s Status) String() string { return string(s) }
