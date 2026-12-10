package store

import (
	"context"
	"math"
	"regexp"
	"strings"

	"ptm/internal/model"
)

type priceKey struct{ provider, model string }

type priceBook map[priceKey]model.ModelPrice

// modelPricesTx lists the user's price table: the shipped defaults, replaced by the user's own
// rows where they have one.
func modelPricesTx(ctx context.Context, tx *Tx) ([]model.ModelPrice, error) {
	rows, err := tx.QueryContext(ctx, `SELECT provider, model, input, output, cache_write, cache_read,
		CASE WHEN owner_id IS NULL THEN 'default' ELSE 'user' END, updated_at
		FROM model_prices p WHERE owner_id = ? OR (owner_id IS NULL AND NOT EXISTS (
			SELECT 1 FROM model_prices o WHERE o.owner_id = ? AND o.provider = p.provider AND o.model = p.model))
		ORDER BY provider, model`, tx.userID, tx.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ModelPrice{}
	for rows.Next() {
		var p model.ModelPrice
		if err := rows.Scan(&p.Provider, &p.Model, &p.Input, &p.Output, &p.CacheWrite, &p.CacheRead, &p.Source, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func priceBookTx(ctx context.Context, tx *Tx) (priceBook, error) {
	prices, err := modelPricesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	b := priceBook{}
	for _, p := range prices {
		b[priceKey{p.Provider, p.Model}] = p
	}
	return b, nil
}

// Suffixes agents put on a model name that do not change its price.
var (
	modelDateSuffix   = regexp.MustCompile(`-\d{8}$`)
	modelEffortSuffix = regexp.MustCompile(`-(minimal|low|medium|high|xhigh|max)$`)
)

// find looks a model up by its exact name, then without its context-window, date or effort
// suffix; a provider's own price wins over a general one, and "*" is the last resort.
func (b priceBook) find(provider, name string) (model.ModelPrice, bool) {
	name = strings.ToLower(name)
	base, _, _ := strings.Cut(name, "[")
	base = modelDateSuffix.ReplaceAllString(base, "")
	names := []string{name, base, modelEffortSuffix.ReplaceAllString(base, "")}
	for _, n := range names {
		for _, prov := range []string{provider, ""} {
			if p, ok := b[priceKey{prov, n}]; ok {
				return p, true
			}
		}
	}
	p, ok := b[priceKey{provider, "*"}]
	return p, ok && provider != ""
}

// estimate prices each token class at the model's list price. The cost is nil when the model
// has no price: unknown is not free.
func (b priceBook) estimate(provider, name string, input, output, cacheWrite, cacheRead int64) (*float64, string) {
	p, ok := b.find(provider, name)
	if !ok {
		return nil, model.CostUnpriced
	}
	usd := (float64(input)*p.Input + float64(output)*p.Output +
		float64(cacheWrite)*p.CacheWrite + float64(cacheRead)*p.CacheRead) / 1e6
	return &usd, model.CostEstimate
}

// costUsage fills in the cost of one usage total. A CostUSD already there is the provider's charge.
func (b priceBook) costUsage(u *model.UsageDelta) {
	if u.CostUSD != nil {
		u.CostBasis = model.CostReported
		return
	}
	u.CostUSD, u.CostBasis = b.estimate(u.Provider, u.Model, u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CachedTokens)
}

// priceAttemptsTx sets each attempt's cost from the usage records counted towards it, so
// every model it used is priced as itself. An attempt without records (telemetry passed to
// ptm_done) is priced from its own tokens and model. An attempt with any unpriced part has no
// total, and one with any estimated part is an estimate.
func priceAttemptsTx(ctx context.Context, tx *Tx, attempts []model.TaskAttempt) error {
	if len(attempts) == 0 {
		return nil
	}
	book, err := priceBookTx(ctx, tx)
	if err != nil {
		return err
	}
	for i := range attempts {
		a := &attempts[i]
		rows, err := tx.QueryContext(ctx, `SELECT provider, model, SUM(input_tokens), SUM(output_tokens),
			SUM(cached_tokens), SUM(cache_write_tokens), SUM(charge_usd)
			FROM model_usage WHERE attempt_id = ? GROUP BY provider, model, charge_usd IS NULL`, a.ID)
		if err != nil {
			return err
		}
		var parts []model.UsageDelta
		for rows.Next() {
			var u model.UsageDelta
			if err := rows.Scan(&u.Provider, &u.Model, &u.InputTokens, &u.OutputTokens,
				&u.CachedTokens, &u.CacheWriteTokens, &u.CostUSD); err != nil {
				_ = rows.Close()
				return err
			}
			parts = append(parts, u)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(parts) == 0 && a.InputTokens+a.OutputTokens+a.CachedTokens+a.CacheWriteTokens > 0 {
			parts = []model.UsageDelta{{Provider: a.Provider, Model: a.Model, InputTokens: a.InputTokens,
				OutputTokens: a.OutputTokens, CachedTokens: a.CachedTokens, CacheWriteTokens: a.CacheWriteTokens}}
		}
		var total float64
		basis := ""
		for j := range parts {
			u := &parts[j]
			book.costUsage(u)
			if u.CostBasis == model.CostUnpriced {
				basis = model.CostUnpriced
				break
			}
			total += *u.CostUSD
			if basis != model.CostEstimate {
				basis = u.CostBasis
			}
		}
		a.CostBasis = basis
		if basis != "" && basis != model.CostUnpriced {
			a.CostUSD = &total
		}
	}
	return nil
}

// ListModelPrices returns the price table the user's costs are estimated from.
func (s *Store) ListModelPrices(ctx context.Context) ([]model.ModelPrice, error) {
	var out []model.ModelPrice
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = modelPricesTx(ctx, tx)
		return err
	})
	return out, err
}

func priceSlot(provider, name string) (string, string, error) {
	provider, name = cleanProvider(provider), strings.ToLower(cleanModel(name))
	if name == "" {
		return "", "", validationErr("model is required")
	}
	if name == "*" && provider == "" {
		return "", "", validationErr(`model "*" needs a provider`)
	}
	return provider, name, nil
}

// SaveModelPrice sets the user's price for a model, overriding any shipped default. User-only.
func (s *Store) SaveModelPrice(ctx context.Context, p model.ModelPrice) (model.ModelPrice, error) {
	var err error
	if p.Provider, p.Model, err = priceSlot(p.Provider, p.Model); err != nil {
		return model.ModelPrice{}, err
	}
	for _, v := range []float64{p.Input, p.Output, p.CacheWrite, p.CacheRead} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return model.ModelPrice{}, validationErr("prices cannot be negative")
		}
	}
	p.Source, p.UpdatedAt = "user", nowUTC()
	err = s.withTx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_prices WHERE owner_id = ? AND provider = ? AND model = ?`,
			tx.userID, p.Provider, p.Model); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO model_prices(owner_id, provider, model, input, output, cache_write, cache_read, updated_at)
			VALUES (?,?,?,?,?,?,?,?)`, tx.userID, p.Provider, p.Model, p.Input, p.Output, p.CacheWrite, p.CacheRead, p.UpdatedAt)
		return err
	})
	if err != nil {
		return model.ModelPrice{}, err
	}
	return p, nil
}

// DeleteModelPrice removes the user's own price, so the default applies again. User-only.
func (s *Store) DeleteModelPrice(ctx context.Context, provider, name string) error {
	provider, name, err := priceSlot(provider, name)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM model_prices WHERE owner_id = ? AND provider = ? AND model = ?`, tx.userID, provider, name)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		return notFoundErr("no price of your own for " + name)
	})
}
