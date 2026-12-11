package instrument

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"envoytrade/internal/domain"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/godhan"
	"github.com/shopspring/decimal"
)

// SyncerStore defines store methods needed by Syncer.
type SyncerStore interface {
	PruneInstrumentsByBroker(ctx context.Context, broker string) (int64, error)
	BatchInsertInstruments(ctx context.Context, instruments []domain.Instrument) error
	ReplaceBrokerInstruments(ctx context.Context, broker string, instruments []domain.Instrument) (int64, error)
	VacuumInstruments(ctx context.Context) error
	InstrumentCountByBroker(ctx context.Context) (map[string]int64, error)
}

// HTTPClient narrows the HTTP client interface for easy mocking.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Syncer manages streaming downloads and transactional replacements of instrument masters.
type Syncer struct {
	store        SyncerStore
	httpClient   HTTPClient
	logger       *slog.Logger
	dhanURL      string
	kiteBaseURL  string
	kotakBaseURL string
	angeloneURL  string
}

// NewSyncer constructs an initialized Syncer.
func NewSyncer(store SyncerStore, logger *slog.Logger) *Syncer {
	return &Syncer{
		store:        store,
		httpClient:   &http.Client{Timeout: 90 * time.Second},
		logger:       logger,
		dhanURL:      godhan.DefaultScripMasterURL,
		kiteBaseURL:  "https://api.kite.trade/instruments",
		kotakBaseURL: "https://lapi.kotaksecurities.com/script-details/1.0/masterscrip",
		angeloneURL:  goangelone.DefaultScripMasterURL,
	}
}

func (s *Syncer) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// SetDhanURL overrides the default Dhan scrip master CSV endpoint (useful for tests).
func (s *Syncer) SetDhanURL(url string) {
	s.dhanURL = url
}

// SetKiteBaseURL overrides the default Kite instruments base endpoint (useful for tests).
func (s *Syncer) SetKiteBaseURL(url string) {
	s.kiteBaseURL = url
}

// SetKotakBaseURL overrides the default Kotak masterscrip base endpoint (useful for tests).
func (s *Syncer) SetKotakBaseURL(url string) {
	s.kotakBaseURL = url
}

// SetAngelOneURL overrides the default Angel One scrip master JSON endpoint (useful for tests).
func (s *Syncer) SetAngelOneURL(url string) {
	s.angeloneURL = url
}

// SetHTTPClient overrides the default HTTP client (useful for tests).
func (s *Syncer) SetHTTPClient(client HTTPClient) {
	s.httpClient = client
}

// mapDhanExchangeSegment maps exchange and segment codes to Dhan's ExchangeSegment.
func mapDhanExchangeSegment(exchange, segment string) string {
	exch := strings.ToUpper(strings.TrimSpace(exchange))
	seg := strings.ToUpper(strings.TrimSpace(segment))

	switch exch {
	case "NSE":
		switch seg {
		case "D":
			return "NSE_FNO"
		case "C":
			return "NSE_CURRENCY"
		case "M":
			return "MCX_COMM"
		default:
			return "NSE_EQ"
		}
	case "BSE":
		switch seg {
		case "D":
			return "BSE_FNO"
		case "C":
			return "BSE_CURRENCY"
		case "M":
			return "MCX_COMM"
		default:
			return "BSE_EQ"
		}
	case "MCX":
		return "MCX_COMM"
	default:
		if seg == "D" {
			return exch + "_FNO"
		}
		if seg == "M" {
			return "MCX_COMM"
		}
		return exch + "_EQ"
	}
}

func dhanSegmentBase(exSeg string) int64 {
	switch exSeg {
	case "NSE_EQ":
		return 1000000000000
	case "NSE_FNO":
		return 1100000000000
	case "BSE_EQ":
		return 1200000000000
	case "BSE_FNO":
		return 1300000000000
	case "MCX_COMM":
		return 1400000000000
	case "NSE_CURRENCY":
		return 1500000000000
	case "BSE_CURRENCY":
		return 1600000000000
	default:
		return 1700000000000
	}
}

func angelOneSegmentBase(exSeg string) int64 {
	switch exSeg {
	case "NSE":
		return 3000000000000
	case "NFO":
		return 3100000000000
	case "BSE":
		return 3200000000000
	case "BFO":
		return 3300000000000
	case "MCX":
		return 3400000000000
	case "CDS":
		return 3500000000000
	default:
		return 3600000000000
	}
}

// assignPartitionedToken offsets secIDInt by segmentBase within a 1e11 bucket and falls
// back to a unique sequence under fallbackBase when secIDInt is out of range or already seen.
func assignPartitionedToken(segmentBase, secIDInt, fallbackBase int64, seenTokens map[int64]struct{}, fallbackSeq *int64) int64 {
	var token int64
	if secIDInt > 0 && secIDInt < 100000000000 {
		token = segmentBase + secIDInt
	}
	if _, exists := seenTokens[token]; token == 0 || exists {
		for {
			*fallbackSeq++
			candidate := fallbackBase + *fallbackSeq
			if _, used := seenTokens[candidate]; !used {
				token = candidate
				break
			}
		}
	}
	seenTokens[token] = struct{}{}
	return token
}

// isDhanEquity reports whether a Dhan scrip record is a cash equity or index instrument.
// In Dhan's scrip master:
//   - Cash equities strictly have SEM_INSTRUMENT_NAME == "EQUITY" and SEM_SEGMENT == "E" (or "G" for EGRs).
//   - Indices have SEM_INSTRUMENT_NAME == "INDEX" and SEM_SEGMENT == "I".
//   - Derivatives strictly have SEM_INSTRUMENT_NAME starting with "OPT" or "FUT" (OPTSTK, OPTIDX, OPTFUT, OPTCUR, FUTSTK, FUTIDX, FUTCOM, FUTCUR).
func isDhanEquity(segment, instrumentName string) bool {
	seg := strings.ToUpper(strings.TrimSpace(segment))
	name := strings.ToUpper(strings.TrimSpace(instrumentName))
	return seg == "E" || seg == "G" || seg == "I" || name == "EQUITY" || name == "INDEX"
}

// SyncDhan streams Dhan scrip master CSV, parses all rows, and upon 100% success replaces Dhan records.
func (s *Syncer) SyncDhan(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.dhanURL, nil)
	if err != nil {
		return fmt.Errorf("create dhan request: %w", err)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch dhan scrips: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected http status %d fetching dhan scrips", resp.StatusCode)
	}

	rawInsts, err := godhan.ParseInstruments(resp.Body)
	if err != nil {
		return fmt.Errorf("parse dhan instruments: %w", err)
	}
	if len(rawInsts) == 0 {
		return errors.New("dhan returned 0 instruments, skipping replacement")
	}

	// Map to domain.Instrument, filtering out equities to match Kite Zerodha (saving only non-equity/derivatives/commodities)
	instruments := make([]domain.Instrument, 0, len(rawInsts))
	seenTokens := make(map[int64]struct{}, len(rawInsts))
	var fallbackSeq int64
	for _, inst := range rawInsts {
		if isDhanEquity(inst.Segment, inst.InstrumentName) {
			continue
		}

		exSeg := mapDhanExchangeSegment(inst.Exchange, inst.Segment)

		secIDInt, _ := strconv.ParseInt(inst.SecurityID, 10, 64)
		// Offset token by exchange segment within [1e12, 2e12) to avoid collisions
		// across Dhan segments (SecurityID is unique per segment, not globally) and with Kite/Kotak/AngelOne.
		var token int64
		if secIDInt > 0 && secIDInt < 100000000000 {
			token = dhanSegmentBase(exSeg) + secIDInt
		}
		if _, exists := seenTokens[token]; token == 0 || exists {
			for {
				fallbackSeq++
				candidate := int64(1800000000000) + fallbackSeq
				if _, used := seenTokens[candidate]; !used {
					token = candidate
					break
				}
			}
		}
		seenTokens[token] = struct{}{}

		lot := int(inst.LotSize)
		if lot <= 0 {
			lot = 1
		}

		var exp *time.Time
		if inst.ExpiryDate != "" {
			layout := "2006-01-02 15:04:05"
			if t, parseErr := time.Parse(layout, inst.ExpiryDate); parseErr == nil {
				exp = &t
			} else if t, parseErr := time.Parse("2006-01-02", inst.ExpiryDate); parseErr == nil {
				exp = &t
			}
		}

		canonicalExchange := strings.ToUpper(strings.TrimSpace(inst.Exchange))
		segment := strings.TrimSpace(inst.Segment)
		if segment == "D" {
			switch canonicalExchange {
			case "NSE":
				canonicalExchange = "NFO"
			case "BSE":
				canonicalExchange = "BFO"
			}
		}

		instruments = append(instruments, domain.Instrument{
			InstrumentToken: token,
			Broker:          "dhan",
			Exchange:        canonicalExchange,
			Tradingsymbol:   strings.TrimSpace(inst.TradingSymbol),
			LotSize:         lot,
			Segment:         segment,
			SecurityID:      inst.SecurityID,
			ExchangeSegment: exSeg,
			Expiry:          exp,
		})
	}

	if len(instruments) == 0 {
		return errors.New("dhan returned 0 non-equity instruments, skipping replacement")
	}

	// 100% Successful parse: Prune existing dhan records
	pruned, err := s.store.PruneInstrumentsByBroker(ctx, "dhan")
	if err != nil {
		return fmt.Errorf("prune dhan instruments: %w", err)
	}
	s.log().Info("dhan instruments pruned", "pruned", pruned)

	// Batch insert in chunks of 5000
	const chunkSize = 5000
	for i := 0; i < len(instruments); i += chunkSize {
		end := i + chunkSize
		if end > len(instruments) {
			end = len(instruments)
		}
		if err := s.store.BatchInsertInstruments(ctx, instruments[i:end]); err != nil {
			return fmt.Errorf("batch insert dhan instruments chunk [%d:%d]: %w", i, end, err)
		}
	}

	// Vacuum to clean dead tuples and refresh query statistics
	if err := s.store.VacuumInstruments(ctx); err != nil {
		s.log().Warn("vacuum instruments after dhan sync failed", "error", err)
	}

	s.log().Info("dhan instruments successfully synced", "count", len(instruments))
	return nil
}

// SyncKite streams Zerodha Kite instruments for specified exchanges and replaces Kite records.
func (s *Syncer) SyncKite(ctx context.Context, exchanges []string) error {
	if len(exchanges) == 0 {
		exchanges = []string{"MCX", "NFO", "BFO", "NCO"}
	}

	allInstruments := make([]domain.Instrument, 0, 50000)

	for _, exch := range exchanges {
		url := fmt.Sprintf("%s/%s", s.kiteBaseURL, exch)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return fmt.Errorf("create kite request for %s: %w", exch, err)
		}

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("fetch kite instruments for %s: %w", exch, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected http status %d fetching kite %s", resp.StatusCode, exch)
		}

		reader := csv.NewReader(resp.Body)
		// Read header
		header, err := reader.Read()
		if err != nil {
			return fmt.Errorf("read kite header %s: %w", exch, err)
		}

		colMap := make(map[string]int, len(header))
		for i, h := range header {
			colMap[strings.TrimSpace(h)] = i
		}

		for {
			row, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("read kite row %s: %w", exch, err)
			}

			tokenIdx := colMap["instrument_token"]
			symIdx := colMap["tradingsymbol"]
			lotIdx := colMap["lot_size"]
			tickIdx := colMap["tick_size"]
			segIdx := colMap["segment"]
			expIdx := colMap["expiry"]

			token, _ := strconv.ParseInt(row[tokenIdx], 10, 64)
			sym := row[symIdx]
			lot, _ := strconv.Atoi(row[lotIdx])
			if lot <= 0 {
				lot = 1
			}
			tick, _ := decimal.NewFromString(row[tickIdx])
			seg := row[segIdx]

			var exp *time.Time
			if expIdx < len(row) && row[expIdx] != "" {
				if t, parseErr := time.Parse("2006-01-02", row[expIdx]); parseErr == nil {
					exp = &t
				}
			}

			allInstruments = append(allInstruments, domain.Instrument{
				InstrumentToken: token,
				Broker:          "kite",
				Exchange:        exch,
				Tradingsymbol:   sym,
				LotSize:         lot,
				TickSize:        tick,
				Segment:         seg,
				Expiry:          exp,
			})
		}
	}

	if len(allInstruments) == 0 {
		return errors.New("kite returned 0 instruments across exchanges, skipping replacement")
	}

	// 100% Successful parse across all exchanges: Prune existing kite records
	pruned, err := s.store.PruneInstrumentsByBroker(ctx, "kite")
	if err != nil {
		return fmt.Errorf("prune kite instruments: %w", err)
	}
	s.log().Info("kite instruments pruned", "pruned", pruned)

	// Batch insert in chunks of 5000
	const chunkSize = 5000
	for i := 0; i < len(allInstruments); i += chunkSize {
		end := i + chunkSize
		if end > len(allInstruments) {
			end = len(allInstruments)
		}
		if err := s.store.BatchInsertInstruments(ctx, allInstruments[i:end]); err != nil {
			return fmt.Errorf("batch insert kite instruments chunk [%d:%d]: %w", i, end, err)
		}
	}

	// Vacuum
	if err := s.store.VacuumInstruments(ctx); err != nil {
		s.log().Warn("vacuum instruments after kite sync failed", "error", err)
	}

	s.log().Info("kite instruments successfully synced", "count", len(allInstruments))
	return nil
}

// SyncKotak downloads and transactionally syncs Kotak Neo instruments (nse_cm, nse_fo, bse_fo, mcx_fo).
func (s *Syncer) SyncKotak(ctx context.Context, segments []string) error {
	if len(segments) == 0 {
		segments = []string{"nse_cm", "nse_fo", "bse_fo", "mcx_fo"}
	}

	var allInstruments []domain.Instrument

	for _, seg := range segments {
		reqURL := s.kotakSegmentURL(seg)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return fmt.Errorf("create kotak request for %s: %w", seg, err)
		}

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("fetch kotak scrips for %s: %w", seg, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected http status %d fetching kotak %s scrips", resp.StatusCode, seg)
		}

		insts, err := parseKotakCSV(resp.Body, seg)
		if err != nil {
			return fmt.Errorf("parse kotak %s instruments: %w", seg, err)
		}
		allInstruments = append(allInstruments, insts...)
	}

	if len(allInstruments) == 0 {
		return errors.New("kotak returned 0 instruments across all segments, skipping replacement")
	}

	// Transactional replacement guard: only prune once 100% of files are parsed
	if _, err := s.store.PruneInstrumentsByBroker(ctx, "kotakneo"); err != nil {
		return fmt.Errorf("prune kotak instruments: %w", err)
	}

	// Chunked batch insertion (5,000 per slice)
	chunkSize := 5000
	for i := 0; i < len(allInstruments); i += chunkSize {
		end := i + chunkSize
		if end > len(allInstruments) {
			end = len(allInstruments)
		}
		if err := s.store.BatchInsertInstruments(ctx, allInstruments[i:end]); err != nil {
			return fmt.Errorf("batch insert kotak instruments chunk [%d:%d]: %w", i, end, err)
		}
	}

	if err := s.store.VacuumInstruments(ctx); err != nil {
		s.log().Warn("vacuum instruments after kotak sync failed", "error", err)
	}

	s.log().Info("kotak instruments successfully synced", "count", len(allInstruments))
	return nil
}

// isAngelOneRetained reports whether an Angel One scrip master entry should be stored.
// Retains all derivatives/commodities (NFO, BFO, MCX, CDS) plus NSE/BSE cash equities (-EQ, -BE)
// because SmartAPI PlaceOrder requires both SymbolToken and TradingSymbol.
func isAngelOneRetained(exchSeg, symbol string) bool {
	ex := strings.ToUpper(strings.TrimSpace(exchSeg))
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		return false
	}
	switch ex {
	case "NFO", "BFO", "MCX", "CDS":
		return true
	case "NSE", "BSE":
		return strings.HasSuffix(sym, "-EQ") || strings.HasSuffix(sym, "-BE")
	default:
		return false
	}
}

func parseAngelExpiry(raw string) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	// Normalize e.g. "26NOV2026" -> "26Nov2026" for Go time.Parse("02Jan2006")
	if len(s) == 9 {
		normalized := s[:2] + strings.ToUpper(s[2:3]) + strings.ToLower(s[3:5]) + s[5:]
		if t, err := time.Parse("02Jan2006", normalized); err == nil {
			return &t
		}
	}
	for _, layout := range []string{"02-Jan-2006", "2006-01-02", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return &t
		}
	}
	return nil
}

// SyncAngelOne streams Angel One's OpenAPIScripMaster.json, filters retained contracts,
// and only upon 100% parse success replaces Angel One records transactionally.
func (s *Syncer) SyncAngelOne(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.angeloneURL, nil)
	if err != nil {
		return fmt.Errorf("create angelone request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch angelone scrips: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected http status %d fetching angelone scrips", resp.StatusCode)
	}

	rawInsts, err := goangelone.ParseInstruments(resp.Body)
	if err != nil {
		return fmt.Errorf("parse angelone instruments: %w", err)
	}
	if len(rawInsts) == 0 {
		return errors.New("angelone returned 0 instruments, skipping replacement")
	}

	instruments := make([]domain.Instrument, 0, len(rawInsts)/2)
	seenTokens := make(map[int64]struct{}, len(rawInsts)/2)
	var fallbackSeq int64
	paiseDivisor := decimal.NewFromInt(100)

	for _, inst := range rawInsts {
		tok := strings.TrimSpace(inst.Token)
		sym := strings.ToUpper(strings.TrimSpace(inst.Symbol))
		exSeg := strings.ToUpper(strings.TrimSpace(inst.ExchSeg))
		if tok == "" || !isAngelOneRetained(exSeg, sym) {
			continue
		}

		secIDInt, _ := strconv.ParseInt(tok, 10, 64)
		// Partition AngelOne tokens by exchange segment within [3e12, 4e12) so identical
		// numeric tokens across segments (e.g. NSE vs CDS) never overwrite each other.
		token := assignPartitionedToken(angelOneSegmentBase(exSeg), secIDInt, 3800000000000, seenTokens, &fallbackSeq)

		lot := int(inst.ParsedLotSize())
		if lot <= 0 {
			lot = 1
		}

		tick := decimal.Zero
		if tsRaw := strings.TrimSpace(inst.TickSize); tsRaw != "" {
			if parsedTick, parseErr := decimal.NewFromString(tsRaw); parseErr == nil && parsedTick.GreaterThan(decimal.Zero) {
				// Angel One OpenAPIScripMaster reports tick_size in paise (e.g. "5.000000" -> 0.05 INR).
				tick = parsedTick.Div(paiseDivisor)
			}
		}

		instruments = append(instruments, domain.Instrument{
			InstrumentToken: token,
			Broker:          "angelone",
			Exchange:        exSeg,
			Tradingsymbol:   sym,
			LotSize:         lot,
			TickSize:        tick,
			Segment:         exSeg,
			SecurityID:      tok,
			ExchangeSegment: exSeg,
			Expiry:          parseAngelExpiry(inst.Expiry),
			RefreshedAt:     time.Now(),
		})
	}

	if len(instruments) == 0 {
		return errors.New("angelone returned 0 retained instruments, skipping replacement")
	}

	pruned, err := s.store.ReplaceBrokerInstruments(ctx, "angelone", instruments)
	if err != nil {
		return fmt.Errorf("replace angelone instruments: %w", err)
	}
	s.log().Info("angelone instruments pruned", "pruned", pruned)

	if err := s.store.VacuumInstruments(ctx); err != nil {
		s.log().Warn("vacuum instruments after angelone sync failed", "error", err)
	}

	s.log().Info("angelone instruments successfully synced", "count", len(instruments))
	return nil
}

func (s *Syncer) kotakSegmentURL(seg string) string {
	base := strings.TrimRight(s.kotakBaseURL, "/")
	if strings.Contains(base, "wso2-scripmaster") {
		today := time.Now().Format("2006-01-02")
		if seg == "nse_cm" {
			return fmt.Sprintf("%s/%s/transformed-v1/nse_cm-v1.csv", base, today)
		}
		if seg == "bse_cm" {
			return fmt.Sprintf("%s/%s/transformed-v1/bse_cm-v1.csv", base, today)
		}
		return fmt.Sprintf("%s/%s/transformed/%s.csv", base, today, seg)
	}
	return fmt.Sprintf("%s/%s.csv", base, seg)
}

func parseKotakCSV(r io.Reader, segment string) ([]domain.Instrument, error) {
	reader := csv.NewReader(r)
	reader.ReuseRecord = true
	reader.FieldsPerRecord = -1

	// Read header
	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}

	colIdx := make(map[string]int)
	for i, col := range header {
		colIdx[strings.TrimSpace(col)] = i
	}

	idxSymbol := -1
	idxTrdSymbol := -1
	idxLotSize := -1
	idxExpiry := -1

	for name, idx := range colIdx {
		switch strings.ToLower(name) {
		case "psymbol", "symbol", "token":
			idxSymbol = idx
		case "ptrdsymbol", "tradingsymbol", "trdsymbol":
			idxTrdSymbol = idx
		case "llotsize", "lotsize":
			idxLotSize = idx
		case "pexpirydate", "expiry", "expirydate":
			idxExpiry = idx
		}
	}

	var results []domain.Instrument
	rowIdx := 0

	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue // skip malformed row
		}
		rowIdx++

		var rawSymbol, trdSymbol string
		if idxSymbol >= 0 && idxSymbol < len(record) {
			rawSymbol = strings.TrimSpace(record[idxSymbol])
		}
		if idxTrdSymbol >= 0 && idxTrdSymbol < len(record) {
			trdSymbol = strings.TrimSpace(record[idxTrdSymbol])
		}
		if rawSymbol == "" || trdSymbol == "" {
			continue
		}

		secIDInt, _ := strconv.ParseInt(rawSymbol, 10, 64)
		// Offset by 20*10^11 to avoid collision with Kite & Dhan
		token := 2000000000000 + secIDInt
		if token <= 2000000000000 {
			token = 2000000000000 + int64(rowIdx)
		}

		lotSize := 1
		if idxLotSize >= 0 && idxLotSize < len(record) {
			if parsedLot, err := strconv.Atoi(strings.TrimSpace(record[idxLotSize])); err == nil && parsedLot > 0 {
				lotSize = parsedLot
			}
		}

		var exp *time.Time
		if idxExpiry >= 0 && idxExpiry < len(record) {
			expStr := strings.TrimSpace(record[idxExpiry])
			if expStr != "" {
				for _, layout := range []string{"02-Jan-2006", "2006-01-02", "02/01/2006", "2006-01-02 15:04:05"} {
					if t, parseErr := time.Parse(layout, expStr); parseErr == nil {
						exp = &t
						break
					}
				}
			}
		}

		exchange := "NSE"
		switch {
		case strings.HasPrefix(segment, "nse_fo") || strings.HasPrefix(segment, "nfo"):
			exchange = "NFO"
		case strings.HasPrefix(segment, "bse_fo") || strings.HasPrefix(segment, "bfo"):
			exchange = "BFO"
		case strings.HasPrefix(segment, "mcx"):
			exchange = "MCX"
		case strings.HasPrefix(segment, "bse"):
			exchange = "BSE"
		default:
			exchange = "NSE"
		}

		results = append(results, domain.Instrument{
			InstrumentToken: token,
			Broker:          "kotakneo",
			Exchange:        exchange,
			Tradingsymbol:   trdSymbol,
			LotSize:         lotSize,
			TickSize:        decimal.NewFromFloat(0.05),
			Segment:         segment,
			SecurityID:      rawSymbol,
			ExchangeSegment: segment,
			Expiry:          exp,
			RefreshedAt:     time.Now(),
		})
	}

	return results, nil
}

// NextRunDuration calculates the duration until the next target hour:minute in IST (Asia/Kolkata).
func NextRunDuration(now time.Time, targetHour, targetMinute int) time.Duration {
	istLocation, locErr := time.LoadLocation("Asia/Kolkata")
	if locErr != nil {
		istLocation = time.FixedZone("IST", 5*3600+1800)
	}

	nowIST := now.In(istLocation)
	nextRun := time.Date(nowIST.Year(), nowIST.Month(), nowIST.Day(), targetHour, targetMinute, 0, 0, istLocation)
	if !nowIST.Before(nextRun) {
		nextRun = nextRun.Add(24 * time.Hour)
	}
	return nextRun.Sub(nowIST)
}

// EnsureBrokerInstrumentsSynced checks if the specified brokers have instruments in the store.
// If any broker has 0 instruments, it triggers an initial sync for that broker.
func (s *Syncer) EnsureBrokerInstrumentsSynced(ctx context.Context, brokers []string, onComplete func(context.Context) error) error {
	counts, err := s.store.InstrumentCountByBroker(ctx)
	if err != nil {
		s.log().Warn("failed to check instrument counts by broker", "error", err)
		return err
	}

	syncedAny := false
	for _, b := range brokers {
		bLower := strings.ToLower(strings.TrimSpace(b))
		if counts[bLower] == 0 {
			s.log().Info("empty instruments table detected for broker, running initial sync", "broker", bLower)
			var syncErr error
			switch bLower {
			case "dhan":
				syncErr = s.SyncDhan(ctx)
			case "kite", "zerodha":
				syncErr = s.SyncKite(ctx, nil)
			case "kotak", "kotakneo":
				syncErr = s.SyncKotak(ctx, nil)
			case "angelone", "angel":
				syncErr = s.SyncAngelOne(ctx)
			}
			if syncErr != nil {
				s.log().Error("initial instrument sync failed", "broker", bLower, "error", syncErr)
			} else {
				s.log().Info("initial instrument sync completed successfully", "broker", bLower)
				syncedAny = true
			}
		}
	}

	if syncedAny && onComplete != nil {
		if err := onComplete(ctx); err != nil {
			s.log().Warn("onComplete callback after initial instrument sync failed", "error", err)
		}
	}

	return nil
}

// SyncBroker syncs instruments for a given broker ("dhan", "kite", "kotak", or "all").
func (s *Syncer) SyncBroker(ctx context.Context, broker string, onComplete func(context.Context) error) error {
	b := strings.ToLower(strings.TrimSpace(broker))
	var errs []error
	if b == "all" || b == "dhan" {
		if err := s.SyncDhan(ctx); err != nil {
			errs = append(errs, fmt.Errorf("sync dhan: %w", err))
		}
	}
	if b == "all" || b == "kite" || b == "zerodha" {
		if err := s.SyncKite(ctx, nil); err != nil {
			errs = append(errs, fmt.Errorf("sync kite: %w", err))
		}
	}
	if b == "all" || b == "kotak" || b == "kotakneo" {
		if err := s.SyncKotak(ctx, nil); err != nil {
			errs = append(errs, fmt.Errorf("sync kotak: %w", err))
		}
	}
	if b == "all" || b == "angelone" || b == "angel" {
		if err := s.SyncAngelOne(ctx); err != nil {
			errs = append(errs, fmt.Errorf("sync angelone: %w", err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if onComplete != nil {
		_ = onComplete(ctx)
	}
	return nil
}

// StartDailyRoutine starts an in-process daily ticker loop targeting targetHour:targetMinute in IST.
// Calls onComplete() after each successful sync cycle.
func (s *Syncer) StartDailyRoutine(ctx context.Context, targetHour, targetMinute int, onComplete func(context.Context) error) {
	go func() {
		for {
			waitDur := NextRunDuration(time.Now(), targetHour, targetMinute)
			s.log().Info("instrument syncer: scheduled next run",
				"target_ist", fmt.Sprintf("%02d:%02d IST", targetHour, targetMinute),
				"wait_hours", fmt.Sprintf("%.2f", waitDur.Hours()),
			)

			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				s.log().Info("instrument syncer: beginning daily refresh")
				
				// Run Dhan sync
				if err := s.SyncDhan(ctx); err != nil {
					s.log().Error("daily sync dhan failed", "error", err)
				}
				
				// Run Kite sync
				if err := s.SyncKite(ctx, nil); err != nil {
					s.log().Error("daily sync kite failed", "error", err)
				}

				// Run Kotak sync
				if err := s.SyncKotak(ctx, nil); err != nil {
					s.log().Error("daily sync kotak failed", "error", err)
				}

				// Run Angel One sync
				if err := s.SyncAngelOne(ctx); err != nil {
					s.log().Error("daily sync angelone failed", "error", err)
				}

				// Trigger cache refresh
				if onComplete != nil {
					if err := onComplete(ctx); err != nil {
						s.log().Error("instrument syncer: onComplete callback failed", "error", err)
					}
				}
			}
		}
	}()
}
