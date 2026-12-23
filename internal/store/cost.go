package store

import (
	"cmp"
	"context"
	"errors"
	"math"
	"regexp"
	"slices"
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
// suffix; a provider's own price wins over a general one. The provider's "*:free" row then prices
// its free variants, and "*" is the last resort.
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
	if strings.HasSuffix(name, ":free") {
		if p, ok := b[priceKey{provider, "*:free"}]; ok {
			return p, true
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
	usage, err := attemptUsageTx(ctx, tx, attempts)
	if err != nil {
		return err
	}
	for i := range attempts {
		a := &attempts[i]
		parts := usage[a.ID]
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

// attemptUsageTx reads the usage counted towards each attempt, by provider, model and whether
// the provider charged for it, in one query.
func attemptUsageTx(ctx context.Context, tx *Tx, attempts []model.TaskAttempt) (map[int64][]model.UsageDelta, error) {
	ids := make([]int64, len(attempts))
	for i, a := range attempts {
		ids[i] = a.ID
	}
	rows, err := tx.QueryContext(ctx, `SELECT attempt_id, provider, model, SUM(input_tokens), SUM(output_tokens),
		SUM(cached_tokens), SUM(cache_write_tokens), SUM(charge_usd)
		FROM model_usage WHERE attempt_id IN (SELECT value FROM json_each(?))
		GROUP BY attempt_id, provider, model, charge_usd IS NULL`, idList(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]model.UsageDelta{}
	for rows.Next() {
		var id int64
		var u model.UsageDelta
		if err := rows.Scan(&id, &u.Provider, &u.Model, &u.InputTokens, &u.OutputTokens,
			&u.CachedTokens, &u.CacheWriteTokens, &u.CostUSD); err != nil {
			return nil, err
		}
		out[id] = append(out[id], u)
	}
	return out, rows.Err()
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

// freeModelsTx lists the user's free models: those whose enabled profiles are all in expense
// tier 0. A free tier may serve a model that has a list price.
func freeModelsTx(ctx context.Context, tx *Tx) (map[priceKey]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT provider, model_slug FROM model_profiles WHERE owner_id = ? AND enabled = 1
		GROUP BY provider, model_slug HAVING MAX(COALESCE(expense_tier, ?)) = ?`, tx.userID, model.ExpenseMax, model.ExpenseFree)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[priceKey]bool{}
	for rows.Next() {
		var k priceKey
		if err := rows.Scan(&k.provider, &k.model); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// SpendOn totals the list-price cost of the user's model usage on day (YYYY-MM-DD, UTC)
// across all their projects, for the daily budget gate (PTM-468). A provider's reported charge
// counts as itself and a free model costs nothing. Usage that has no price is listed, since the
// total leaves it out: unknown is not free (PTM-904).
func (s *Store) SpendOn(ctx context.Context, day string) (model.DaySpend, error) {
	var out model.DaySpend
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT u.provider, u.model, SUM(u.input_tokens), SUM(u.output_tokens),
			SUM(u.cached_tokens), SUM(u.cache_write_tokens), SUM(u.charge_usd)
			FROM model_usage u JOIN projects p ON p.id = u.project_id WHERE `+ownedBy+` AND u.day = ?
			GROUP BY u.provider, u.model, u.charge_usd IS NULL`, tx.userID, day)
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
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		book, err := priceBookTx(ctx, tx)
		if err != nil {
			return err
		}
		free, err := freeModelsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, u := range parts {
			if u.CostUSD == nil && free[priceKey{u.Provider, u.Model}] {
				continue
			}
			book.costUsage(&u)
			if u.CostUSD != nil {
				out.USD += *u.CostUSD
			} else {
				out.Unpriced = append(out.Unpriced, unpricedModel(u))
			}
		}
		sortUnpriced(out.Unpriced)
		return nil
	})
	return out, err
}

func unpricedModel(u model.UsageDelta) model.UnpricedModel {
	return model.UnpricedModel{Provider: u.Provider, Model: u.Model, InputTokens: u.InputTokens,
		OutputTokens: u.OutputTokens, CachedTokens: u.CachedTokens, CacheWriteTokens: u.CacheWriteTokens}
}

// sortUnpriced puts the models with the most tokens first.
func sortUnpriced(ms []model.UnpricedModel) {
	slices.SortFunc(ms, func(a, b model.UnpricedModel) int {
		return cmp.Or(cmp.Compare(b.Tokens(), a.Tokens()), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
	})
}

// unpricedModelsTx lists the models without a price in the usage of the projects where selects
// (on projects p), with their tokens: usage records, whether or not an attempt claimed them, and
// attempts that have none (telemetry passed to ptm_done).
func unpricedModelsTx(ctx context.Context, tx *Tx, book priceBook, where string, args ...any) ([]model.UnpricedModel, error) {
	rows, err := tx.QueryContext(ctx, `SELECT provider, model, SUM(input), SUM(output), SUM(cached), SUM(cache_write) FROM (
			SELECT u.provider, u.model, u.input_tokens input, u.output_tokens output, u.cached_tokens cached, u.cache_write_tokens cache_write
			FROM model_usage u JOIN projects p ON p.id = u.project_id `+where+` AND u.charge_usd IS NULL
			UNION ALL
			SELECT ta.provider, ta.model, ta.input_tokens, ta.output_tokens, ta.cached_tokens, ta.cache_write_tokens
			FROM task_attempts ta JOIN projects p ON p.id = ta.project_id `+where+`
				AND NOT EXISTS (SELECT 1 FROM model_usage mu WHERE mu.attempt_id = ta.id))
		GROUP BY provider, model HAVING SUM(input + output + cached + cache_write) > 0`, append(slices.Clone(args), args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.UnpricedModel
	for rows.Next() {
		var m model.UnpricedModel
		if err := rows.Scan(&m.Provider, &m.Model, &m.InputTokens, &m.OutputTokens, &m.CachedTokens, &m.CacheWriteTokens); err != nil {
			return nil, err
		}
		if _, ok := book.find(m.Provider, m.Model); !ok {
			out = append(out, m)
		}
	}
	sortUnpriced(out)
	return out, rows.Err()
}

// estimateMinSamples is how many finished dispatched attempts at a band its token history
// needs before it replaces the default estimate.
const estimateMinSamples = 3

// DefaultRunTokens is the conservative token estimate for one dispatched run at band (1..9)
// when the band has too little history: agent runs re-read their context, so input dominates.
func DefaultRunTokens(band int) (input, output int64) {
	band = max(1, min(band, 9))
	return int64(band) * 100_000, int64(band) * 10_000
}

// EstimateRunCostUSD estimates the list-price cost of one run of provider/model at band, from
// the mean tokens of the user's finished dispatched attempts at that band, or DefaultRunTokens
// when there are fewer than estimateMinSamples. priced is false when the model has no price.
func (s *Store) EstimateRunCostUSD(ctx context.Context, provider, name string, band int) (usd float64, priced bool, err error) {
	err = s.withReadTx(ctx, func(tx *Tx) error {
		var n int64
		var in, out, cached, write float64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(AVG(a.input_tokens), 0), COALESCE(AVG(a.output_tokens), 0),
			COALESCE(AVG(a.cached_tokens), 0), COALESCE(AVG(a.cache_write_tokens), 0)
			FROM task_attempts a JOIN projects p ON p.id = a.project_id
			WHERE `+ownedBy+` AND a.band = ? AND a.dispatch_run_id IS NOT NULL AND a.ended_at IS NOT NULL
			AND a.input_tokens + a.output_tokens + a.cached_tokens + a.cache_write_tokens > 0`,
			tx.userID, band).Scan(&n, &in, &out, &cached, &write); err != nil {
			return err
		}
		u := model.UsageDelta{Provider: cleanProvider(provider), Model: cleanModel(name)}
		if n >= estimateMinSamples {
			u.InputTokens, u.OutputTokens = int64(math.Ceil(in)), int64(math.Ceil(out))
			u.CachedTokens, u.CacheWriteTokens = int64(math.Ceil(cached)), int64(math.Ceil(write))
		} else {
			u.InputTokens, u.OutputTokens = DefaultRunTokens(band)
		}
		book, err := priceBookTx(ctx, tx)
		if err != nil {
			return err
		}
		book.costUsage(&u)
		if u.CostUSD != nil {
			usd, priced = *u.CostUSD, true
		}
		return nil
	})
	return usd, priced, err
}
