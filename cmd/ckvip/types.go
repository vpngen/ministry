package main

import (
	"time"

	"github.com/google/uuid"
)

// PaidUser is one good of the partner's paid-users feed. Every row used to
// count as a VIP good; since PRO goods (subscriptions and socket keys) travel
// in the same feed, product_id decides (config.proProductIDs skips them).
type PaidUser struct {
	UserID             uuid.UUID `json:"user_id"`
	GoodID             string    `json:"good_id"`
	GoodExpiryDateTime time.Time `json:"good_expiry_datetime"`
	ProductID          string    `json:"product_id"`
	ProductProvider    string    `json:"product_provider"` // Tribute | Debit | ...
	ProductPrice       string    `json:"product_price"`
	ProductCurrency    string    `json:"product_currency"`
}

type PaidUsersPesponse struct {
	Result        string     `json:"result"`
	ExecutionTime float64    `json:"execution_time"`
	Data          []PaidUser `json:"data"`
}

type VipBrigade struct {
	RawBrigadeID uuid.UUID `json:"raw_brigade_id"`
	BrigadeID    uuid.UUID `json:"brigade_id"`
	ExpiredAt    time.Time `json:"expiration"`
	UsersCount   int       `json:"users_count"`
}
