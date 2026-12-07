// Live token catalog: every token Jupiter's Tokens API tags verified plus every xStock from xStocks' public asset
// list, each cross-checked against Jupiter's token data. A token is listed only if Jupiter gives it decimals, a price
// and liquidity, the sign it has a USDC route; USDC itself is left out. xStocks are kind stock, the rest crypto, and
// every Token-2022 mint is read on chain to see whether it carries the Scaled UI Amount extension. Symbols stay
// unique: on a clash the xStock wins, then a static fallback token, then the one with more liquidity. Each dropped
// token (a symbol clash or an unusable symbol) is logged only when it first appears or changes, and every refresh
// logs one summary line with the counts. Static fallback mints keep their fallback symbol so existing market names
// never change.
//
// RunCatalog refreshes the list every JUPITER_CATALOG_REFRESH. A failed refresh keeps the last good list, as does a
// refresh that would drop more than 20% of it. Once the list is older than JUPITER_CATALOG_MAX_AGE, quotes and orders
// in tokens outside the static fallback fail closed and their markets show as closed.

package jupiter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Live catalog limits: the most mints per Jupiter search, the most xStocks pages read, the xStocks page size and the share of the list one refresh may drop, in percent.
const (
	searchBatchSize = 100
	maxXStockPages  = 50
	xStockPageSize  = 100
	maxShrinkPct    = 20
)

// solanaNetwork is the xStocks network name of Solana deployments.
const solanaNetwork = "Solana"

// symbolPattern matches a token symbol safe to use in a market name and a URL path.
var symbolPattern = regexp.MustCompile(`^[A-Za-z0-9$._-]{1,32}$`)

// errCatalogShrink is returned when a refresh would drop too much of the catalog.
var errCatalogShrink = errors.New("jupiter: live catalog shrank too much")

// fallbackSymbols maps each static fallback mint to its fixed symbol.
var fallbackSymbols = func() map[string]string {
	out := make(map[string]string, len(defaultCatalog))
	for _, t := range defaultCatalog {
		out[t.Mint] = t.Symbol
	}
	return out
}()

// tokenStats is how busy a token is, as Jupiter last reported: 24h dollar volume, dollar liquidity and when its first pool was created, each nil when unknown, and whether xStocks has halted its trading.
type tokenStats struct {
	volume24h *string
	liquidity *string
	listedAt  *time.Time
	halted    bool
}

// catalogState is one catalog: its tokens, lookups by market symbol and mint, their stats and when it was fetched, which is zero for a static catalog.
type catalogState struct {
	tokens   []Token
	bySymbol map[string]Token
	byMint   map[string]Token
	stats    map[string]tokenStats
	fetched  time.Time
}

// newCatalogState indexes tokens by market symbol and mint.
func newCatalogState(tokens []Token, stats map[string]tokenStats, fetched time.Time) *catalogState {
	s := &catalogState{tokens: tokens, bySymbol: make(map[string]Token, len(tokens)), byMint: make(map[string]Token, len(tokens)), stats: stats, fetched: fetched}
	for _, t := range tokens {
		s.bySymbol[symbolOf(t)] = t
		s.byMint[t.Mint] = t
	}
	return s
}

// jupToken is one token as Jupiter's Tokens API returns it, keeping the fields the catalog uses.
type jupToken struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Symbol       string    `json:"symbol"`
	Decimals     *int      `json:"decimals"`
	TokenProgram string    `json:"tokenProgram"`
	USDPrice     venue.Num `json:"usdPrice"`
	Liquidity    venue.Num `json:"liquidity"`
	FirstPool    *struct {
		CreatedAt string `json:"createdAt"`
	} `json:"firstPool"`
	Stats24h *struct {
		BuyVolume  venue.Num `json:"buyVolume"`
		SellVolume venue.Num `json:"sellVolume"`
	} `json:"stats24h"`
}

// xStockAsset is one asset in xStocks' public asset list, keeping its symbol, name, halt flag and deployments.
type xStockAsset struct {
	Symbol          string `json:"symbol"`
	Name            string `json:"name"`
	IsTradingHalted bool   `json:"isTradingHalted"`
	Deployments     []struct {
		Address string `json:"address"`
		Network string `json:"network"`
	} `json:"deployments"`
}

// xStocksPage is one page of xStocks' public asset list.
type xStocksPage struct {
	Nodes []xStockAsset `json:"nodes"`
	Page  struct {
		HasNextPage bool `json:"hasNextPage"`
	} `json:"page"`
}

// solanaMint returns the asset's Solana mint address, or "" when it has none.
func (a xStockAsset) solanaMint() string {
	for _, d := range a.Deployments {
		if d.Network == solanaNetwork && d.Address != "" {
			return d.Address
		}
	}
	return ""
}

// RunCatalog refreshes the live catalog now and then every JUPITER_CATALOG_REFRESH until ctx ends, logging failed refreshes; with JUPITER_TOKENS set the catalog is fixed and it returns at once.
func (c *Client) RunCatalog(ctx context.Context) {
	if !c.cfg.live() {
		return
	}
	tick := time.NewTicker(c.cfg.CatalogRefresh)
	defer tick.Stop()
	for {
		if err := c.refreshCatalog(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("jupiter catalog refresh failed, keeping the last good list", zap.Error(err), zap.Time("lastGood", c.cat.Load().fetched))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// refreshCatalog fetches the verified tokens and the xStocks, builds the catalog, marks Scaled UI Amount mints and installs it.
func (c *Client) refreshCatalog(ctx context.Context) error {
	var verified []jupToken
	if err := c.callAt(ctx, c.jupCatalog, http.MethodGet, "/tokens/v2/tag", url.Values{"query": {"verified"}}, nil, &verified); err != nil {
		return fmt.Errorf("verified tokens: %w", err)
	}
	stocks, err := c.fetchXStocks(ctx)
	if err != nil {
		return fmt.Errorf("xstocks: %w", err)
	}
	stockInfo, err := c.searchTokens(ctx, missingStockMints(stocks, verified))
	if err != nil {
		return fmt.Errorf("xstock token data: %w", err)
	}
	tokens, stats, token2022, issues := buildCatalog(verified, stockInfo, stocks, c.log)
	c.issues.report(c.log, issues, len(tokens))
	if err := c.markScaled(ctx, tokens, token2022); err != nil {
		return err
	}
	return c.installCatalog(tokens, stats)
}

// fetchXStocks reads every page of xStocks' public asset list for Solana.
func (c *Client) fetchXStocks(ctx context.Context) ([]xStockAsset, error) {
	var all []xStockAsset
	for page := range maxXStockPages {
		q := url.Values{"network": {solanaNetwork}, "page": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(xStockPageSize)}}
		var res xStocksPage
		if err := c.callAt(ctx, c.xstocks, http.MethodGet, "/public/assets", q, nil, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Nodes...)
		if !res.Page.HasNextPage || len(res.Nodes) == 0 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("asset list exceeds %d pages: %w", maxXStockPages, venue.ErrUpstream)
}

// missingStockMints returns the Solana mints of the xStocks the verified list does not already hold.
func missingStockMints(stocks []xStockAsset, verified []jupToken) []string {
	have := make(map[string]bool, len(verified))
	for _, t := range verified {
		have[t.ID] = true
	}
	var out []string
	for _, a := range stocks {
		if m := a.solanaMint(); m != "" && !have[m] {
			have[m] = true
			out = append(out, m)
		}
	}
	return out
}

// searchTokens asks Jupiter's Tokens API for the given mints, at most searchBatchSize per request.
func (c *Client) searchTokens(ctx context.Context, mints []string) ([]jupToken, error) {
	var out []jupToken
	for batch := range slices.Chunk(mints, searchBatchSize) {
		var page []jupToken
		if err := c.callAt(ctx, c.jupCatalog, http.MethodGet, "/tokens/v2/search", url.Values{"query": {strings.Join(batch, ",")}}, nil, &page); err != nil {
			return nil, err
		}
		out = append(out, page...)
	}
	return out, nil
}

// candidate is one token that qualified for the catalog, with what decides a symbol clash.
type candidate struct {
	token     Token
	stats     tokenStats
	liquidity *big.Rat
	pinned    bool
}

// issueKind names why the catalog dropped a token.
type issueKind string

// The reasons the catalog drops a token that otherwise qualified.
const (
	issueClash    issueKind = "symbol clash"
	issueUnusable issueKind = "unusable symbol"
)

// catalogIssue is one token the catalog dropped: why, its mint and symbol, and for a clash the mint kept instead.
type catalogIssue struct {
	kind   issueKind
	mint   string
	symbol string
	kept   string
}

// issueLog remembers the dropped tokens of the last refresh so each is logged only when it first appears or changes.
type issueLog struct {
	mu   sync.Mutex
	seen map[string]catalogIssue
}

// report logs every dropped token that is new or changed since the last refresh, then one summary line with the counts.
func (l *issueLog) report(log *zap.Logger, issues []catalogIssue, tokens int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := make(map[string]catalogIssue, len(issues))
	counts := map[issueKind]int{}
	for _, is := range issues {
		key := string(is.kind) + ":" + is.mint
		seen[key] = is
		counts[is.kind]++
		if prev, ok := l.seen[key]; ok && prev == is {
			continue
		}
		switch is.kind {
		case issueClash:
			log.Warn("jupiter catalog: symbol clash, keeping the xstock or more liquid token",
				zap.String("symbol", is.symbol), zap.String("kept", is.kept), zap.String("dropped", is.mint))
		case issueUnusable:
			log.Info("jupiter catalog: unusable symbol, skipped", zap.String("symbol", is.symbol), zap.String("mint", is.mint))
		}
	}
	l.seen = seen
	log.Info("jupiter catalog refreshed", zap.Int("tokens", tokens),
		zap.Int("symbolClashes", counts[issueClash]), zap.Int("unusableSymbols", counts[issueUnusable]))
}

// buildCatalog merges the verified tokens and the xStocks with their Jupiter data into a catalog sorted by symbol, returning the tokens, their stats, the mints on Token-2022 and the tokens it dropped for a symbol clash or an unusable symbol.
func buildCatalog(verified, stockInfo []jupToken, stocks []xStockAsset, log *zap.Logger) ([]Token, map[string]tokenStats, []string, []catalogIssue) {
	byStockMint := map[string]xStockAsset{}
	for _, a := range stocks {
		if m := a.solanaMint(); m != "" {
			byStockMint[m] = a
		}
	}
	info := map[string]jupToken{}
	for _, t := range slices.Concat(verified, stockInfo) {
		info[t.ID] = t
	}
	for mint, a := range byStockMint {
		if _, ok := info[mint]; !ok {
			log.Warn("jupiter catalog: xstock unknown to jupiter, skipped", zap.String("symbol", a.Symbol), zap.String("mint", mint))
		}
	}
	var cands []candidate
	var token2022 []string
	var issues []catalogIssue
	for mint, jt := range info {
		stock, isStock := byStockMint[mint]
		cand, ok := qualify(jt, stock, isStock, log)
		if !ok {
			continue
		}
		if !usableSymbol(cand.token.Symbol) {
			issues = append(issues, catalogIssue{kind: issueUnusable, mint: mint, symbol: cand.token.Symbol})
			continue
		}
		cands = append(cands, cand)
		if jt.TokenProgram == solana.Token2022Program {
			token2022 = append(token2022, mint)
		}
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		if a.token.Kind != b.token.Kind {
			return cmp.Compare(boolRank(a.token.Kind == KindStock), boolRank(b.token.Kind == KindStock))
		}
		if a.pinned != b.pinned {
			return cmp.Compare(boolRank(a.pinned), boolRank(b.pinned))
		}
		if c := b.liquidity.Cmp(a.liquidity); c != 0 {
			return c
		}
		return strings.Compare(a.token.Mint, b.token.Mint)
	})
	taken := map[string]Token{}
	stats := map[string]tokenStats{}
	tokens := make([]Token, 0, len(cands))
	for _, cd := range cands {
		if winner, clash := taken[cd.token.Symbol]; clash {
			issues = append(issues, catalogIssue{kind: issueClash, mint: cd.token.Mint, symbol: cd.token.Symbol, kept: winner.Mint})
			continue
		}
		taken[cd.token.Symbol] = cd.token
		stats[cd.token.Mint] = cd.stats
		tokens = append(tokens, cd.token)
	}
	slices.SortFunc(tokens, func(a, b Token) int { return strings.Compare(a.Symbol, b.Symbol) })
	slices.Sort(token2022)
	slices.SortFunc(issues, func(a, b catalogIssue) int {
		return cmp.Or(strings.Compare(string(a.kind), string(b.kind)), strings.Compare(a.mint, b.mint))
	})
	return tokens, stats, token2022, issues
}

// usableSymbol reports whether a symbol is safe for a market name and is not the quote symbol.
func usableSymbol(sym string) bool {
	return symbolPattern.MatchString(sym) && !strings.EqualFold(sym, quoteSymbol)
}

// boolRank orders true before false.
func boolRank(b bool) int {
	if b {
		return 0
	}
	return 1
}

// qualify turns a Jupiter token into a catalog candidate, refusing USDC and a token with no or bad decimals, no price or no liquidity; buildCatalog checks the symbol.
func qualify(jt jupToken, stock xStockAsset, isStock bool, log *zap.Logger) (candidate, bool) {
	if jt.ID == USDCMint || jt.Decimals == nil || *jt.Decimals < 0 || *jt.Decimals > maxDecimals {
		return candidate{}, false
	}
	if _, err := solana.ParseKey(jt.ID); err != nil {
		return candidate{}, false
	}
	price, okPrice := new(big.Rat).SetString(string(jt.USDPrice))
	liq, okLiq := new(big.Rat).SetString(string(jt.Liquidity))
	if !okPrice || !okLiq || price.Sign() <= 0 || liq.Sign() <= 0 {
		return candidate{}, false
	}
	t := Token{Symbol: jt.Symbol, Name: jt.Name, Mint: jt.ID, Decimals: *jt.Decimals, Kind: KindCrypto}
	st := tokenStats{liquidity: venue.USD(string(jt.Liquidity))}
	if jt.Stats24h != nil {
		st.volume24h = venue.USDSum(string(jt.Stats24h.BuyVolume), string(jt.Stats24h.SellVolume))
	}
	if jt.FirstPool != nil {
		st.listedAt = venue.ParseListedAt(jt.FirstPool.CreatedAt)
	}
	if isStock {
		t.Kind, t.Symbol, st.halted = KindStock, stock.Symbol, stock.IsTradingHalted
		t.Name = cmp.Or(stock.Name, jt.Name)
		if jt.Symbol != stock.Symbol {
			log.Info("jupiter catalog: xstock symbol differs from jupiter's, using xstocks'", zap.String("xstocks", stock.Symbol), zap.String("jupiter", jt.Symbol))
		}
	}
	sym, pinned := fallbackSymbols[t.Mint]
	if pinned {
		t.Symbol = sym
	}
	return candidate{token: t, stats: st, liquidity: liq, pinned: pinned}, true
}

// markScaled reads every Token-2022 mint on chain and flags the tokens whose mint carries the Scaled UI Amount extension; with no Solana client a catalog holding Token-2022 mints is refused.
func (c *Client) markScaled(ctx context.Context, tokens []Token, token2022 []string) error {
	if len(token2022) == 0 {
		return nil
	}
	if c.sol == nil {
		return fmt.Errorf("jupiter: token-2022 mints need a solana client: %w", venue.ErrNotConfigured)
	}
	found, err := c.sol.ScaledUIAmounts(ctx, token2022)
	if err != nil {
		return fmt.Errorf("jupiter: read token-2022 mints: %w: %w", venue.ErrUpstream, err)
	}
	for i := range tokens {
		_, tokens[i].ScaledUI = found[tokens[i].Mint]
	}
	return nil
}

// installCatalog swaps in a newly fetched catalog, refusing an empty or invalid one and one that drops more than maxShrinkPct percent of the current live list, which is logged and kept.
func (c *Client) installCatalog(tokens []Token, stats map[string]tokenStats) error {
	if err := validateCatalog(tokens); err != nil {
		return err
	}
	old := c.cat.Load()
	if !old.fetched.IsZero() && len(tokens)*100 < len(old.tokens)*(100-maxShrinkPct) {
		c.log.Error("jupiter catalog refresh would drop too many tokens, keeping the old list",
			zap.Int("old", len(old.tokens)), zap.Int("new", len(tokens)))
		return fmt.Errorf("%w: %d tokens down to %d", errCatalogShrink, len(old.tokens), len(tokens))
	}
	c.cat.Store(newCatalogState(tokens, stats, c.now()))
	return nil
}

// stale reports whether a live catalog is older than JUPITER_CATALOG_MAX_AGE; a static catalog never is.
func (c *Client) stale(cat *catalogState) bool {
	return !cat.fetched.IsZero() && c.now().Sub(cat.fetched) > c.cfg.CatalogMaxAge
}

// tradable reports whether a token may be quoted and traded from this catalog: always for a static fallback token, and for any other only while the live catalog is within its maximum age.
func (c *Client) tradable(cat *catalogState, t Token) bool {
	_, pinned := fallbackSymbols[t.Mint]
	return pinned || !c.stale(cat)
}
