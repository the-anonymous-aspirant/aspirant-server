package handlers

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"aspirant-online/server/data_models"
)

// PayPal activity CSV parsing for the invoicing app (system_3 #8367-B1).
//
// Built against PayPal's documented Activity Download layout
// (developer.paypal.com/docs/reports/online-reports/activity-download) until
// the operator's anonymised sample arrives (#8367 decision 3). Columns are
// found by header name, never by position, in English or German, because the
// export's language and column set follow the account's settings. Nothing is
// guessed: a file whose dates cannot be read unambiguously is refused rather
// than imported with a coin-flip day/month order (spec §10).

// Payment kinds a PayPal row can import as.
const (
	paypalKindIncoming   = "incoming"
	paypalKindWithdrawal = "withdrawal"
)

// Skip reasons reported in the import summary.
const (
	paypalSkipNotCompleted = "not_completed"
	paypalSkipConversion   = "currency_conversion"
	paypalSkipHold         = "hold_or_authorization"
	paypalSkipBankTopUp    = "bank_topup"
	paypalSkipNonPositive  = "zero_or_negative_credit"
	paypalSkipFee          = "fee"
	paypalSkipOutgoing     = "outgoing"
	paypalSkipMemo         = "memo"
	paypalSkipNoID         = "missing_transaction_id"
	paypalSkipReversal     = "reversal"
	paypalSkipReversed     = "reversed"
)

// Date orders accepted for NN/NN/YYYY dates.
const (
	paypalDateOrderAuto = ""
	paypalDateOrderDMY  = "dmy"
	paypalDateOrderMDY  = "mdy"
)

// paypalMaxRowTextBytes caps the text the importable rows carry in total. A
// CSV can never store more than its 5 MB upload, but an .xlsx cell holds a
// reference to a shared string, so one long string referenced from every row
// fanned a 0.1 MB upload out to 382 MB of stored text (@security F1, c60958
// on system_3 #9872). The cap sits here so it covers both formats.
const paypalMaxRowTextBytes = 32 << 20

// ErrPayPalDateOrderAmbiguous is returned when every slash date in the file
// reads both ways; the caller must pass the order explicitly.
// ErrPayPalDateOrdersDisagree is a file whose slashed dates read one way
// on some lines and the other way on others.
// ErrPayPalNotActivityExport is a file whose header lacks the activity
// export's columns: a CSV or sheet, but not PayPal's (system_3 #12300).
var ErrPayPalNotActivityExport = errors.New("not a PayPal activity export")

var ErrPayPalDateOrdersDisagree = errors.New("dates in the file disagree on day/month order")

// paypalValueError is a value on one line of the file that cannot be read.
// Line is the line ze can find: the physical line of a CSV, the row number
// of a sheet. Code tells the causes apart; Value is the cell as written
// (system_3 #12300, c77188 group 4).
type paypalValueError struct {
	Line        int
	Code, Value string
	msg         string
}

func (e *paypalValueError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("line %d: %s", e.Line, e.msg)
	}
	return e.msg
}

func amountRefusal(code, raw, why string) *paypalValueError {
	return &paypalValueError{Code: code, Value: raw, msg: fmt.Sprintf("amount %q %s", raw, why)}
}

// atLine places a value error on its line; any other error is prefixed.
func atLine(line int, err error) error {
	var ve *paypalValueError
	if errors.As(err, &ve) {
		ve.Line = line
		return ve
	}
	return fmt.Errorf("line %d: %w", line, err)
}

var ErrPayPalDateOrderAmbiguous = errors.New("every date in the file reads as both day/month and month/day; re-upload with date_order=dmy or date_order=mdy")

type paypalRow struct {
	Kind           string
	TransactionID  string
	ReferenceTxnID string
	PaidOn         time.Time
	Currency       string
	GrossCents     int64
	FeeCents       int64
	NetCents       int64
	SenderName     string
	SenderEmail    string
	Note           string
	// Category is the payment category the row imports with: uncategorised,
	// or refund for money returned to zir (#9862-A1).
	Category string
}

// paypalExpenseRow is an outgoing payment the owner made from PayPal: a
// would-be work expense, offered for review and never stored by the import
// itself (system_3 #10414-B2). AmountCents is positive. PayeeName is the
// counterparty.
type paypalExpenseRow struct {
	TransactionID  string
	ReferenceTxnID string
	PaidOn         time.Time
	Currency       string
	AmountCents    int64
	PayeeName      string
	Note           string
}

// paypalRefundRow is a row that belongs to a payment of money in (system_3
// #12350, Words): a Refund paid, a Reversal, or a Reversal returned, by the
// kinds of data_models. Its ReferenceTxnID names the payment, or the reversal
// a return answers; AmountCents is positive. FeeCents is the row's Fee as the
// file gives it. SkipReason is the reason the parser counts it under in
// Skipped, as it did before rows were stored, so the handler can take a
// stored or already imported row back out of the skipped counts.
type paypalRefundRow struct {
	Kind       string
	FeeCents   int64
	SkipReason string
	paypalExpenseRow
}

type paypalParseResult struct {
	Rows     []paypalRow
	RowsRead int
	Skipped  map[string]int
	// Expenses are the outgoing rows offered as expense candidates. Each is
	// also counted in Skipped[outgoing], since none is imported as a payment.
	Expenses []paypalExpenseRow
	// RefundRows are the file's refund and reversal rows (system_3 #12350).
	// Each still counts under its skip reason (reversal, outgoing) here; the
	// handler takes back out the ones it stores or finds already imported.
	RefundRows []paypalRefundRow
	// OutgoingIDs are the own ids of the file's withdrawals and outgoing
	// payments, cancelled in the file or not: a row naming one of them is
	// skipped (ruling 4, line e). A refund or reversal row is not one.
	OutgoingIDs map[string]bool
}

// paypalColumns maps each field to the header spellings it may carry, already
// normalised (lower case, single spaces). English from PayPal's report spec,
// German from the localised export.
var paypalColumns = map[string][]string{
	"date": {"date", "datum"},
	"name": {"name"},
	// PayPal's statement CSV names the Type column "Description" (system_3
	// #10023, the operator's real export).
	"type":           {"type", "description", "typ", "beschreibung"},
	"status":         {"status"},
	"currency":       {"currency", "währung"},
	"gross":          {"gross", "brutto"},
	"fee":            {"fee", "gebühr"},
	"net":            {"net", "netto"},
	"from_email":     {"from email address", "absender e-mail-adresse", "absender-e-mail-adresse", "von e-mail-adresse"},
	"transaction_id": {"transaction id", "transaktionscode", "transaktions-id", "transaktions id"},
	"reference_id":   {"reference txn id", "zugehöriger transaktionscode"},
	"subject":        {"subject", "betreff"},
	"note":           {"note", "hinweis"},
	"item_title":     {"item title", "artikelbezeichnung"},
	"balance_impact": {"balance impact", "auswirkung auf guthaben"},
	// The running balance a statement prints on every posted row. Only its
	// presence is read (see mapPayPalColumns). The German statement's
	// spelling is not known from a real export yet, so it is not guessed.
	"balance": {"balance"},
}

// Status is required unless the file is a statement: PayPal's statement CSV
// has no Status column, and every row it lists carries a Balance, i.e. is
// posted (system_3 #10023). So a file needs Status or Balance; where Status
// exists, a row must read completed to import. A file with neither (an
// activity export with its Status column cut, say) is still refused, so its
// Pending or Denied rows cannot import as paid (security on PR 168, c61953).
var paypalRequiredColumns = []string{"date", "name", "type", "currency", "gross", "transaction_id"}

// Classification vocabularies, matched as lower-cased substrings of Type and
// Status. PayPal's Type is a free-text T-code description (report spec), so
// these lists are the tested fixture the operator's sample will extend.
var (
	paypalCompletedStatuses = []string{"completed", "abgeschlossen", "erfolgreich"}
	paypalConversionTypes   = []string{"currency conversion", "währungsumrechnung"}
	paypalHoldTypes         = []string{"hold", "einbehalt", "reserve", "authorization", "autorisierung"}
	paypalBankTopUpTypes    = []string{"bank deposit to pp account", "bankgutschrift", "einzahlung auf", "aufladung"}
	paypalWithdrawalTypes   = []string{"withdrawal", "abbuchung", "auszahlung", "transfer to bank", "überweisung auf bankkonto"}
	paypalFeeTypes          = []string{"fee", "gebühr"}
	paypalCreditImpacts     = []string{"credit", "haben", "gutschrift"}
	paypalDebitImpacts      = []string{"debit", "soll", "belastung"}
	paypalMemoImpacts       = []string{"memo"}
	// From the Type strings on a real statement (system_3 #9862, upload 112):
	// "Reversal of ACH Withdrawal Transaction" credits back a bounced
	// withdrawal under the withdrawal's own transaction id, and "Payment
	// Refund" is money returned, not earned. The German spellings are PayPal
	// UI terms, not yet seen in a real export.
	paypalReversalTypes = []string{"reversal", "storno", "rückbuchung"}
	// paypalChargebackType makes a debit a Reversal of its payment (system_3
	// #12350, Words): PayPal's "Chargeback" takes the money back under the
	// payment's id. Its "Chargeback Reversal" is a reversal type already.
	paypalRefundTypes = []string{"refund", "rückzahlung", "erstattung"}
)

const paypalChargebackType = "chargeback"

func absCents(c int64) int64 {
	if c < 0 {
		return -c
	}
	return c
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

var (
	spaceRun    = regexp.MustCompile(`\s+`)
	isoCurrency = regexp.MustCompile(`^[A-Z]{3}$`)
)

// mojibakeBOM is a UTF-8 BOM whose three bytes were read as Latin-1 and
// written out again as UTF-8. The operator's real statement CSV begins with
// it, inside the first quoted header cell (system_3 #10023).
const mojibakeBOM = "\u00ef\u00bb\u00bf"

func normaliseHeader(h string) string {
	// Peel outer quotes, spaces and a BOM in either spelling until nothing
	// changes: the real first cell reads `ï»¿"Date"` once CSV-decoded.
	for {
		t := strings.Trim(h, "\" \t")
		t = strings.TrimPrefix(t, "\ufeff")
		t = strings.TrimPrefix(t, mojibakeBOM)
		if t == h {
			break
		}
		h = t
	}
	return strings.ToLower(spaceRun.ReplaceAllString(strings.TrimSpace(h), " "))
}

// windows1252High maps 0x80-0x9F, the only range where Windows-1252 differs
// from Latin-1 (0x81, 0x8D, 0x8F, 0x90, 0x9D are unassigned and kept as-is).
var windows1252High = [32]rune{
	'€', 0x81, '‚', 'ƒ', '„', '…', '†', '‡', 'ˆ', '‰', 'Š', '‹', 'Œ', 0x8D, 'Ž', 0x8F,
	0x90, '‘', '’', '“', '”', '•', '–', '—', '˜', '™', 'š', '›', 'œ', 0x9D, 'ž', 'Ÿ',
}

// toUTF8 accepts UTF-8 (with or without BOM) and falls back to Windows-1252,
// the encoding older Excel round-trips leave behind.
func toUTF8(b []byte) string {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + len(b)/8)
	for _, c := range b {
		switch {
		case c < 0x80:
			sb.WriteByte(c)
		case c < 0xA0:
			sb.WriteRune(windows1252High[c-0x80])
		default:
			sb.WriteRune(rune(c))
		}
	}
	return sb.String()
}

// sniffDelimiter picks the separator that splits the header line most.
func sniffDelimiter(headerLine string) rune {
	best, bestN := ',', strings.Count(headerLine, ",")
	for _, d := range []rune{';', '\t'} {
		if n := strings.Count(headerLine, string(d)); n > bestN {
			best, bestN = d, n
		}
	}
	return best
}

// parseCents reads a localised money string ("1.234,56", "1,234.56", "-0,35",
// "20.00", "€ 5") into integer cents without going through a float.
func parseCents(raw string) (int64, error) {
	return parseCentsIn(raw, 0)
}

// paypalAmountNoise is what an amount may carry besides its digits, sign and
// separators: spaces, currency signs and the Swiss thousands apostrophe.
var paypalAmountNoise = strings.NewReplacer(" ", "", " ", "", "€", "", "$", "", "£", "", "'", "")

// paypalDecimalSeparator reads which separator the file's amounts use for
// decimals: the later of the two in an amount that has both ("1,234.56"), or
// the one before a 1-2 digit tail ("20.00"). It answers 0 when no amount
// shows it, or when amounts disagree (system_3 #12260).
func paypalDecimalSeparator(amounts []string) byte {
	var seen byte
	for _, raw := range amounts {
		s := strings.TrimLeft(paypalAmountNoise.Replace(strings.TrimSpace(raw)), "+-")
		lastComma, lastDot := strings.LastIndex(s, ","), strings.LastIndex(s, ".")
		var sep byte
		switch {
		case lastComma >= 0 && lastDot >= 0:
			sep = ','
			if lastDot > lastComma {
				sep = '.'
			}
		case lastComma >= 0 || lastDot >= 0:
			at := max(lastComma, lastDot)
			if tail := len(s) - at - 1; tail == 1 || tail == 2 {
				sep = s[at]
			}
		}
		if sep == 0 {
			continue
		}
		if seen != 0 && seen != sep {
			return 0
		}
		seen = sep
	}
	return seen
}

// parseCentsIn reads an amount as parseCents does. decimal is the file's
// decimal separator when its other amounts show one (paypalDecimalSeparator),
// else 0. A lone separator before three digits is then decimals, not a
// thousands group, and refused as too many (system_3 #12260).
func parseCentsIn(raw string, decimal byte) (int64, error) {
	s := strings.TrimSpace(raw)
	s = paypalAmountNoise.Replace(s)
	if s == "" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	intPart, frac := s, ""
	lastComma, lastDot := strings.LastIndex(s, ","), strings.LastIndex(s, ".")
	decimalAt := -1
	switch {
	case lastComma >= 0 && lastDot >= 0:
		decimalAt = lastComma
		if lastDot > lastComma {
			decimalAt = lastDot
		}
	case lastComma >= 0 || lastDot >= 0:
		at := lastComma
		if lastDot >= 0 {
			at = lastDot
		}
		// One separator: a 1-2 digit tail is decimals, a 3-digit tail is a
		// thousands group ("1.234" is one thousand two hundred thirty-four),
		// unless the file uses that separator for decimals. A longer tail is
		// never a group: "20.0000" is twenty with too many decimals, not two
		// hundred thousand (system_3 #12260).
		switch tail := len(s) - at - 1; {
		case tail == 1 || tail == 2:
			decimalAt = at
		case tail > 3 || (tail == 3 && s[at] == decimal):
			return 0, amountRefusal(codeAmountDecimals, raw, "has more than two decimals")
		}
	}
	if decimalAt >= 0 {
		intPart, frac = s[:decimalAt], s[decimalAt+1:]
	}
	intPart = strings.NewReplacer(",", "", ".", "").Replace(intPart)
	if intPart == "" {
		intPart = "0"
	}
	// Digits only from here: ParseInt would take a sign of its own, and a
	// second sign ("--100000001", "5.-1") would slip past the ceiling below
	// as a negative and flip back to a huge positive (security c76329).
	if strings.TrimLeft(intPart, "0123456789") != "" || strings.TrimLeft(frac, "0123456789") != "" {
		return 0, amountRefusal(codeInvalidAmount, raw, "is not a number")
	}
	if len(frac) > 2 {
		return 0, amountRefusal(codeAmountDecimals, raw, "has more than two decimals")
	}
	for len(frac) < 2 {
		frac += "0"
	}
	whole, err := strconv.ParseInt(intPart, 10, 64)
	if errors.Is(err, strconv.ErrRange) {
		return 0, amountRefusal(codeAmountTooLarge, raw, "is above 100000000 euros")
	}
	if err != nil {
		return 0, amountRefusal(codeInvalidAmount, raw, "is not a number")
	}
	cents, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, amountRefusal(codeInvalidAmount, raw, "is not a number")
	}
	// The hand entry's ceiling (maxUnitPriceCents): no file amount above it
	// is real, and it keeps every sum far inside int64.
	if whole > maxUnitPriceCents/100 || whole*100+cents > maxUnitPriceCents {
		return 0, amountRefusal(codeAmountTooLarge, raw, "is above 100000000 euros")
	}
	v := whole*100 + cents
	if neg {
		v = -v
	}
	return v, nil
}

var (
	dottedDate = regexp.MustCompile(`^(\d{1,2})\.(\d{1,2})\.(\d{4})$`)
	isoDate    = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`)
	slashDate  = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})/(\d{4})$`)
)

// resolveDateOrder decides how NN/NN/YYYY dates read across the whole file.
func resolveDateOrder(dates []string, requested string) (string, error) {
	if requested == paypalDateOrderDMY || requested == paypalDateOrderMDY {
		return requested, nil
	}
	if requested != paypalDateOrderAuto {
		return "", fmt.Errorf("date_order must be dmy or mdy, got %q", requested)
	}
	sawSlash, firstOver12, secondOver12 := false, false, false
	for _, d := range dates {
		m := slashDate.FindStringSubmatch(strings.TrimSpace(d))
		if m == nil {
			continue
		}
		sawSlash = true
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		firstOver12 = firstOver12 || a > 12
		secondOver12 = secondOver12 || b > 12
	}
	switch {
	case !sawSlash:
		return paypalDateOrderAuto, nil
	case firstOver12 && secondOver12:
		return "", ErrPayPalDateOrdersDisagree
	case firstOver12:
		return paypalDateOrderDMY, nil
	case secondOver12:
		return paypalDateOrderMDY, nil
	default:
		return "", ErrPayPalDateOrderAmbiguous
	}
}

func parsePayPalDate(raw, order string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	var y, mo, d int
	if m := dottedDate.FindStringSubmatch(s); m != nil {
		d, _ = strconv.Atoi(m[1])
		mo, _ = strconv.Atoi(m[2])
		y, _ = strconv.Atoi(m[3])
	} else if m := isoDate.FindStringSubmatch(s); m != nil {
		y, _ = strconv.Atoi(m[1])
		mo, _ = strconv.Atoi(m[2])
		d, _ = strconv.Atoi(m[3])
	} else if m := slashDate.FindStringSubmatch(s); m != nil {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		y, _ = strconv.Atoi(m[3])
		if order == paypalDateOrderMDY {
			mo, d = a, b
		} else {
			d, mo = a, b
		}
	} else {
		return time.Time{}, &paypalValueError{Code: codeInvalidDate, Value: raw, msg: fmt.Sprintf("date %q is not in a recognised format", raw)}
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != mo || t.Day() != d {
		return time.Time{}, &paypalValueError{Code: codeInvalidDate, Value: raw, msg: fmt.Sprintf("date %q is not a calendar date", raw)}
	}
	return t, nil
}

// mapPayPalColumns finds each field's column by header name.
func mapPayPalColumns(header []string) (map[string]int, error) {
	col := map[string]int{}
	for i, h := range header {
		n := normaliseHeader(h)
		for field, aliases := range paypalColumns {
			if _, seen := col[field]; seen {
				continue
			}
			for _, a := range aliases {
				if n == a {
					col[field] = i
				}
			}
		}
	}
	var missing []string
	for _, f := range paypalRequiredColumns {
		if _, ok := col[f]; !ok {
			missing = append(missing, f)
		}
	}
	_, hasStatus := col["status"]
	_, hasBalance := col["balance"]
	if !hasStatus && !hasBalance {
		missing = append(missing, "status (or a statement's balance)")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: missing column(s) %s", ErrPayPalNotActivityExport, strings.Join(missing, ", "))
	}
	return col, nil
}

// ParsePayPalActivityCSV turns a PayPal activity CSV into payment rows.
func ParsePayPalActivityCSV(data []byte, dateOrder string) (*paypalParseResult, error) {
	// A NUL cannot be stored in text; it is dropped from every cell, as the
	// N26 CSV parser drops control characters (system_3 #12268).
	text := strings.ReplaceAll(toUTF8(data), "\x00", "")
	firstLine := text
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		firstLine = text[:i]
	}
	r := csv.NewReader(strings.NewReader(text))
	r.Comma = sniffDelimiter(firstLine)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("could not read the header row: %w", err)
	}
	col, err := mapPayPalColumns(header)
	if err != nil {
		return nil, err
	}

	var records [][]string
	var lines []int
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("malformed CSV: %w", err)
		}
		if len(rec) == 1 && strings.TrimSpace(rec[0]) == "" {
			continue
		}
		// The line the record starts on, counted as an editor counts it,
		// so a quoted field over two lines does not shift the rest.
		line, _ := r.FieldPos(0)
		records = append(records, rec)
		lines = append(lines, line)
	}
	return parsePayPalRecords(col, records, nil, lines, dateOrder)
}

// excelSerialDate converts an Excel date serial to a calendar date. In the
// 1900 system, day 1 is 1900-01-01 and Excel counts a 29 February 1900 that
// never was, so from 1 March 1900 on the serial counts from 1899-12-30. The
// 1904 system counts from 1904-01-01. The fraction is the time of day.
func excelSerialDate(serial float64, date1904 bool) (time.Time, error) {
	if serial < 61 && !date1904 || serial < 0 || serial > 2958465 {
		return time.Time{}, fmt.Errorf("date serial %v is outside the dates a payment can have", serial)
	}
	epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	if date1904 {
		epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return epoch.AddDate(0, 0, int(math.Floor(serial))), nil
}

// ParsePayPalActivityXLSX turns a PayPal activity Excel file into payment
// rows. The first non-empty row of the first worksheet is the header, read by
// name as in the CSV. A numeric date cell is an Excel date serial, and a
// numeric money cell is rounded to cents (Excel stores 17.72 as
// 17.719999999999999).
func ParsePayPalActivityXLSX(data []byte, dateOrder string) (*paypalParseResult, error) {
	sheet, err := readXLSXFirstSheet(data)
	if err != nil {
		return nil, err
	}
	empty := func(row []xlsxInCell) bool {
		for _, c := range row {
			if strings.TrimSpace(c.Text) != "" {
				return false
			}
		}
		return true
	}
	rows, nums := sheet.Rows, sheet.RowNums
	for len(rows) > 0 && empty(rows[0]) {
		rows, nums = rows[1:], nums[1:]
	}
	if len(rows) == 0 {
		return nil, errors.New("the worksheet is empty")
	}
	header := make([]string, len(rows[0]))
	for i, c := range rows[0] {
		header[i] = c.Text
	}
	col, err := mapPayPalColumns(header)
	if err != nil {
		return nil, err
	}
	money := map[int]bool{}
	for _, f := range []string{"gross", "fee", "net"} {
		if i, ok := col[f]; ok {
			money[i] = true
		}
	}
	var records [][]string
	// written marks the money cells this reader wrote from a number: always
	// a dot and two decimals, so never evidence of the file's separator
	// (system_3 #12260, design_agent c76354).
	var written [][]bool
	var lines []int
	for k, row := range rows[1:] {
		if empty(row) {
			continue
		}
		rec := make([]string, len(row))
		wrote := make([]bool, len(row))
		for i, c := range row {
			switch {
			case !c.IsNum:
				rec[i] = c.Text
			case i == col["date"]:
				d, err := excelSerialDate(c.Num, sheet.Date1904)
				if err != nil {
					return nil, err
				}
				rec[i] = d.Format("2006-01-02")
			case money[i]:
				rec[i] = strconv.FormatFloat(math.Round(c.Num*100)/100, 'f', 2, 64)
				wrote[i] = true
			default:
				rec[i] = c.Text
			}
		}
		records = append(records, rec)
		written = append(written, wrote)
		lines = append(lines, nums[k+1])
	}
	return parsePayPalRecords(col, records, written, lines, dateOrder)
}

// parsePayPalRecords classifies the records of either export format. Rows
// that are not money in (fees, conversions, holds, outgoing payments) are
// counted per reason in Skipped; withdrawals to the bank come back as
// withdrawal rows so payments can be grouped by bank deposit. A reversal
// cancels the row it reverses, so a bounced withdrawal or a reversed payment
// imports as neither row.
//
// written, when set, marks per record the cells an .xlsx reader wrote from a
// number; they take no part in reading the file's decimal separator.
func parsePayPalRecords(col map[string]int, records [][]string, written [][]bool, lines []int, dateOrder string) (*paypalParseResult, error) {
	get := func(rec []string, field string) string {
		i, ok := col[field]
		if !ok || i >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[i])
	}

	dates := make([]string, 0, len(records))
	for _, rec := range records {
		dates = append(dates, get(rec, "date"))
	}
	order, err := resolveDateOrder(dates, dateOrder)
	if err != nil {
		return nil, err
	}

	res := &paypalParseResult{RowsRead: len(records), Skipped: map[string]int{}, OutgoingIDs: map[string]bool{}}
	// reversals maps a transaction id to the signed gross of each reversal
	// row naming it, by its own id (a reversal can carry the id of the row it
	// reverses) or by its reference id. It cancels withdrawals and outgoing
	// payments, as before.
	reversals := map[string][]int64{}
	// ownIDReversals are the reversals that carry their payment's own id and
	// no Reference Txn ID: the only reversals that still cancel a payment of
	// money in within the file (system_3 #12350, ruling 2). A reversal that
	// names a payment by Reference Txn ID is a row of its own, stored beside
	// the payment, so both months are right.
	ownIDReversals := map[string][]int64{}
	_, hasStatus := col["status"]
	var candidates []paypalRow
	var expenses []paypalExpenseRow
	textBytes := 0
	// keepRow adds a refund or reversal row, counted against the text cap.
	keepRow := func(kind, reason string, rec []string, gross, fee int64) error {
		u, ok := paypalExpenseFromRecord(get, rec, order, -absCents(gross))
		if !ok {
			return nil
		}
		textBytes += len(u.TransactionID) + len(u.ReferenceTxnID) + len(u.Currency) + len(u.PayeeName) + len(u.Note)
		if textBytes > paypalMaxRowTextBytes {
			return fmt.Errorf("the file's rows carry more than %d MB of text", paypalMaxRowTextBytes>>20)
		}
		res.RefundRows = append(res.RefundRows, paypalRefundRow{Kind: kind, FeeCents: fee, SkipReason: reason, paypalExpenseRow: u})
		return nil
	}
	// Which separator the file's amounts use for decimals, read from all of
	// them (system_3 #12260).
	var amounts []string
	for r, rec := range records {
		for _, f := range []string{"gross", "fee", "net"} {
			if i, ok := col[f]; ok && r < len(written) && i < len(written[r]) && written[r][i] {
				continue
			}
			amounts = append(amounts, get(rec, f))
		}
	}
	decimal := paypalDecimalSeparator(amounts)
	for i, rec := range records {
		line := i + 2 // 1-based, after the header, when no lines are given
		if i < len(lines) {
			line = lines[i]
		}
		typ := strings.ToLower(get(rec, "type"))
		status := strings.ToLower(get(rec, "status"))
		impact := strings.ToLower(get(rec, "balance_impact"))

		gross, err := parseCentsIn(get(rec, "gross"), decimal)
		if err != nil {
			return nil, atLine(line, err)
		}
		fee, err := parseCentsIn(get(rec, "fee"), decimal)
		if err != nil {
			return nil, atLine(line, err)
		}
		net, err := parseCentsIn(get(rec, "net"), decimal)
		if err != nil {
			return nil, atLine(line, err)
		}
		if _, hasNet := col["net"]; !hasNet {
			net = gross + fee
		}

		// Without a Balance Impact column, the sign of Gross says which way
		// the money moved.
		credit, debit, memo := containsAny(impact, paypalCreditImpacts), containsAny(impact, paypalDebitImpacts), containsAny(impact, paypalMemoImpacts)
		if impact == "" {
			credit, debit = gross > 0, gross < 0
		}

		// Which of the three row kinds this is, if any (system_3 #12350,
		// Words). Never a row: a memo, a hold, fee, withdrawal, conversion
		// or bank top-up type, a row with no Reference Txn ID or no PayPal
		// id of its own. Status is checked first, below.
		rowKind := ""
		if !memo && gross != 0 && get(rec, "reference_id") != "" && get(rec, "transaction_id") != "" &&
			!containsAny(typ, paypalHoldTypes) && !containsAny(typ, paypalFeeTypes) && !containsAny(typ, paypalWithdrawalTypes) &&
			!containsAny(typ, paypalConversionTypes) && !containsAny(typ, paypalBankTopUpTypes) {
			switch {
			case debit && (containsAny(typ, paypalReversalTypes) || strings.Contains(typ, paypalChargebackType)):
				rowKind = data_models.PayPalRowReversal
			case debit && containsAny(typ, paypalRefundTypes):
				rowKind = data_models.PayPalRowRefundPaid
			case credit && containsAny(typ, paypalReversalTypes):
				rowKind = data_models.PayPalRowReversalReturned
			}
		}

		kind := ""
		switch {
		case hasStatus && !containsAny(status, paypalCompletedStatuses):
			res.Skipped[paypalSkipNotCompleted]++
			rowKind = ""
		case containsAny(typ, paypalReversalTypes):
			res.Skipped[paypalSkipReversal]++
			for _, id := range []string{get(rec, "transaction_id"), get(rec, "reference_id")} {
				if id != "" {
					reversals[id] = append(reversals[id], gross)
				}
			}
			if own := get(rec, "transaction_id"); own != "" && get(rec, "reference_id") == "" {
				ownIDReversals[own] = append(ownIDReversals[own], gross)
			}
			// A row the file cannot describe cleanly is left out, as an
			// expense candidate is: the file still imports.
			if rowKind != "" {
				if err := keepRow(rowKind, paypalSkipReversal, rec, gross, fee); err != nil {
					return nil, err
				}
			}
		case containsAny(typ, paypalConversionTypes):
			res.Skipped[paypalSkipConversion]++
		case containsAny(typ, paypalHoldTypes):
			res.Skipped[paypalSkipHold]++
		case memo:
			res.Skipped[paypalSkipMemo]++
		case credit && containsAny(typ, paypalBankTopUpTypes):
			res.Skipped[paypalSkipBankTopUp]++
		case credit && gross <= 0:
			res.Skipped[paypalSkipNonPositive]++
		case credit:
			kind = paypalKindIncoming
		case debit && containsAny(typ, paypalWithdrawalTypes):
			kind = paypalKindWithdrawal
			if id := get(rec, "transaction_id"); id != "" {
				res.OutgoingIDs[id] = true
			}
		case debit && containsAny(typ, paypalFeeTypes):
			res.Skipped[paypalSkipFee]++
		default:
			res.Skipped[paypalSkipOutgoing]++
			// Money ze paid out is a would-be work expense. A refund ze
			// paid, or a chargeback, that names a payment by Reference Txn
			// ID is a row of that payment (system_3 #12350), never an
			// expense candidate. A refund with no Reference Txn ID stays a
			// skipped outgoing row, and a chargeback with none stays a
			// candidate. A row the file cannot describe cleanly is left out
			// rather than failing the file: outgoing rows were never
			// validated before #10414-B2, and a file that imported then must
			// still import.
			if rowKind != "" {
				if err := keepRow(rowKind, paypalSkipOutgoing, rec, gross, fee); err != nil {
					return nil, err
				}
				break
			}
			if debit && gross < 0 {
				if id := get(rec, "transaction_id"); id != "" {
					res.OutgoingIDs[id] = true
				}
			}
			if debit && gross < 0 && !containsAny(typ, paypalRefundTypes) {
				if e, ok := paypalExpenseFromRecord(get, rec, order, gross); ok {
					textBytes += len(e.TransactionID) + len(e.ReferenceTxnID) + len(e.Currency) + len(e.PayeeName) + len(e.Note)
					if textBytes > paypalMaxRowTextBytes {
						return nil, fmt.Errorf("the file's rows carry more than %d MB of text", paypalMaxRowTextBytes>>20)
					}
					expenses = append(expenses, e)
				}
			}
		}
		if kind == "" {
			continue
		}

		txnID := get(rec, "transaction_id")
		if txnID == "" {
			res.Skipped[paypalSkipNoID]++
			continue
		}
		paidOn, err := parsePayPalDate(get(rec, "date"), order)
		if err != nil {
			return nil, atLine(line, err)
		}
		// The currency is printed and exported, so it must be a real ISO
		// code, not free text from the file (@security N6, c51502 on #8374).
		currency := strings.ToUpper(get(rec, "currency"))
		if !isoCurrency.MatchString(currency) {
			raw := get(rec, "currency")
			return nil, &paypalValueError{Line: line, Code: codeInvalidCurrency, Value: raw,
				msg: fmt.Sprintf("currency %q is not a three-letter ISO code", raw)}
		}

		var notes []string
		for _, f := range []string{"item_title", "subject", "note"} {
			if v := get(rec, f); v != "" {
				notes = append(notes, v)
			}
		}
		row := paypalRow{
			Kind:           kind,
			TransactionID:  txnID,
			ReferenceTxnID: get(rec, "reference_id"),
			PaidOn:         paidOn,
			Currency:       currency,
			GrossCents:     gross,
			FeeCents:       fee,
			NetCents:       net,
			SenderName:     get(rec, "name"),
			SenderEmail:    strings.ToLower(get(rec, "from_email")),
			Note:           strings.Join(notes, " | "),
			Category:       data_models.PaymentCategoryUncategorised,
		}
		if kind == paypalKindIncoming && containsAny(typ, paypalRefundTypes) {
			row.Category = data_models.PaymentCategoryRefund
		}
		if kind == paypalKindWithdrawal {
			// A withdrawal is money leaving PayPal for the bank: keep it as
			// a positive deposit amount, and it has no sender.
			row.GrossCents, row.NetCents = -gross, -net
			row.SenderEmail = ""
		}
		textBytes += len(row.TransactionID) + len(row.ReferenceTxnID) + len(row.Currency) +
			len(row.SenderName) + len(row.SenderEmail) + len(row.Note)
		if textBytes > paypalMaxRowTextBytes {
			return nil, fmt.Errorf("the file's rows carry more than %d MB of text", paypalMaxRowTextBytes>>20)
		}
		candidates = append(candidates, row)
	}
	// A reversal may come before or after the row it reverses in the file,
	// so the cancelling runs once every row is classified. A reversal undoes
	// a row only when it moves the same amount the other way: a "Chargeback
	// Reversal" returns money to zir under the original payment's reference,
	// and that payment stands.
	for _, row := range candidates {
		signed := row.GrossCents
		if row.Kind == paypalKindWithdrawal {
			signed = -signed
		}
		// A payment of money in is cancelled only by a reversal that
		// carries its own id and no Reference Txn ID (ruling 2); a
		// withdrawal by either, as before.
		cancelling := reversals[row.TransactionID]
		if row.Kind == paypalKindIncoming {
			cancelling = ownIDReversals[row.TransactionID]
		}
		undone := false
		for _, g := range cancelling {
			if g == -signed {
				undone = true
			}
		}
		if undone {
			res.Skipped[paypalSkipReversed]++
			continue
		}
		res.Rows = append(res.Rows, row)
	}
	// An outgoing payment that was reversed (the same amount coming back
	// under its id) is no expense either.
	for _, e := range expenses {
		undone := false
		for _, g := range reversals[e.TransactionID] {
			if g == e.AmountCents {
				undone = true
			}
		}
		if !undone {
			res.Expenses = append(res.Expenses, e)
		}
	}
	return res, nil
}

// paypalExpenseFromRecord builds the expense candidate for one outgoing
// record, or reports false when the record lacks a transaction id, a
// readable date or an ISO currency.
func paypalExpenseFromRecord(get func([]string, string) string, rec []string, order string, gross int64) (paypalExpenseRow, bool) {
	txnID := get(rec, "transaction_id")
	if txnID == "" {
		return paypalExpenseRow{}, false
	}
	paidOn, err := parsePayPalDate(get(rec, "date"), order)
	if err != nil {
		return paypalExpenseRow{}, false
	}
	currency := strings.ToUpper(get(rec, "currency"))
	if !isoCurrency.MatchString(currency) {
		return paypalExpenseRow{}, false
	}
	var notes []string
	for _, f := range []string{"item_title", "subject", "note"} {
		if v := get(rec, f); v != "" {
			notes = append(notes, v)
		}
	}
	return paypalExpenseRow{
		TransactionID:  txnID,
		ReferenceTxnID: get(rec, "reference_id"),
		PaidOn:         paidOn,
		Currency:       currency,
		AmountCents:    -gross,
		PayeeName:      get(rec, "name"),
		Note:           strings.Join(notes, " | "),
	}, true
}
