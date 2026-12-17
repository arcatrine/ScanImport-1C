package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var kinds = []struct{ id, label, doc1C, folder string }{
	{"auto", "Автоопределение", "", ""},
	{"asset_acceptance", "Принятие к учёту ОС или НМА", "ПринятиеКУчетуОС", "Принятие к учету объектов ОС"},
	{"asset_receipt", "Поступление ОС или НМА", "ПоступлениеОС", "Поступление ОС"},
	{"materials_receipt", "Поступление материалов", "ПоступлениеМЗ", "Поступление МЗ"},
	{"asset_writeoff", "Списание ОС или НМА", "СписаниеОбъектовОС", "Списание объектов ОС"},
	{"asset_transfer", "Перемещение ОС или НМА", "НакладнаяНаВнутреннееПеремещениеОС2", "Накладная на внутреннее перемещение ОС-2"},
	{"invoice", "Расходная накладная", "Накладная", "Накладная"},
	{"requisition", "Накладная-требование", "НакладнаяТребование", "Накладная-требование"},
	{"requisition_0315006", "Требование-накладная (0315006)", "ТребованиеНакладная0315006", "Требование-накладная 0315006"},
	{"modernization", "Модернизация ОС", "МодернизацияОС", "Модернизация ОС"},
	{"unknown", "Другой / не определён", "", "Требует проверки вида"},
}

func kindLabel(id string) string {
	for _, kind := range kinds {
		if kind.id == id {
			return kind.label
		}
	}
	return ""
}

func kindTargetDoc(id string, title text) string {
	if id == "requisition" && regexp.MustCompile(`(?i)0315006|^требовани\pL*\s*[-–—]\s*накладн`).MatchString(strings.TrimSpace(string(title))) {
		return "ТребованиеНакладная0315006"
	}
	for _, kind := range kinds {
		if kind.id == id {
			return kind.doc1C
		}
	}
	return ""
}

func kindFolderName(id string, targetDoc string) string {
	if targetDoc == "ТребованиеНакладная0315006" {
		return "Требование-накладная 0315006"
	}
	for _, kind := range kinds {
		if kind.id == id && kind.folder != "" {
			return kind.folder
		}
	}
	return "Требует проверки вида"
}

type text string

func (t *text) UnmarshalJSON(data []byte) error {
	var value any
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return err
	}
	switch value := value.(type) {
	case string:
		*t = text(strings.TrimSpace(value))
	case json.Number:
		*t = text(value)
	case nil:
		*t = ""
	default:
		return fmt.Errorf("ожидался текст или число")
	}
	return nil
}

type item struct {
	Section   text `json:"section"`
	Name      text `json:"name"`
	Inventory text `json:"inventory_number"`
	Serial    text `json:"serial_number"`
	Unit      text `json:"unit"`
	Quantity  text `json:"quantity"`
	Price     text `json:"price"`
	Amount    text `json:"amount"`
}

func (i item) values() map[string]text {
	return map[string]text{"section": i.Section, "name": i.Name, "inventory_number": i.Inventory,
		"serial_number": i.Serial, "unit": i.Unit, "quantity": i.Quantity, "price": i.Price, "amount": i.Amount}
}

type document struct {
	Kind           string `json:"kind"`
	TargetDocument string `json:"target_document,omitempty"`
	Title          text   `json:"title"`
	Number         text   `json:"number"`
	Date           text   `json:"date"`
	DateCandidate  text   `json:"date_candidate,omitempty"`
	SuspiciousDate bool   `json:"suspicious_date,omitempty"`
	Duplicate      bool   `json:"duplicate,omitempty"`
	DuplicateOf    string `json:"duplicate_of,omitempty"`
	Organization   text   `json:"organization"`
	Sender         text   `json:"sender"`
	Recipient      text   `json:"recipient"`
	Total          text   `json:"total"`
	Notes          text   `json:"notes"`
	Depreciation   text   `json:"depreciation,omitempty"`
	Reason         text   `json:"reason,omitempty"`
	Conclusion     text   `json:"conclusion,omitempty"`
	Items          []item `json:"items"`
	Review         []text `json:"review"`
	Rotation       int    `json:"rotation"`
	Hash           string `json:"hash,omitempty"`
	SourcePhoto    string `json:"source_photo,omitempty"`
}

func (d document) values() map[string]text {
	return map[string]text{"title": d.Title, "number": d.Number, "date": d.Date, "organization": d.Organization,
		"sender": d.Sender, "recipient": d.Recipient, "total": d.Total, "notes": d.Notes,
		"depreciation": d.Depreciation, "reason": d.Reason, "conclusion": d.Conclusion}
}

var titlePatterns = []struct {
	pattern *regexp.Regexp
	kind    string
}{
	{regexp.MustCompile(`журнал\s*[-–—]?\s*ордер|оборотно.сальдов`), "unknown"},
	{regexp.MustCompile(`модернизац|реконструкц|дооборудован|[оo][сc]\s*[-–—]?\s*3($|[^\pL\d])`), "modernization"},
	{regexp.MustCompile(`расходн\pL*\s+накладн`), "invoice"},
	{regexp.MustCompile(`0315006`), "requisition_0315006"},
	{regexp.MustCompile(`требовани\pL*\s*[-–—]?\s*накладн|накладн\pL*\s*[-–—(]?\s*требован|[мm]\s*[-–—]?\s*11($|[^\pL\d])`), "requisition"},
	{regexp.MustCompile(`списани|[оo][сc]\s*[-–—]?\s*4[аaбb]?($|[^\pL\d])`), "asset_writeoff"},
	{regexp.MustCompile(`приняти\pL*\s+к\s+уч[её]ту`), "asset_acceptance"},
	{regexp.MustCompile(`перемещени|[оo][сc]\s*[-–—]?\s*2($|[^\pL\d])`), "asset_transfer"},
	{regexp.MustCompile(`поступлени\pL*\s+(ос($|[^\pL])|основн\pL*\s+средств|нма)|при[её]м\pL*[-–—\s]+передач\pL*\s+(объект\pL*\s+|групп\pL*\s+)?основн|[оo][сc]\s*[-–—]?\s*1[аaбb]?($|[^\pL\d])`), "asset_receipt"},
	{regexp.MustCompile(`приходн\pL*\s+ордер|[мm]\s*[-–—]?\s*4($|[^\pL\d])|поступлени\pL*\s+(материал|товар|запас|мз($|[^\pL]))|товарн\pL*\s+накладн|торг\s*[-–—]?\s*12($|[^\pL\d])`), "materials_receipt"},
}

func classify(title text, fallback string) string {
	lower := strings.ToLower(string(title))
	for _, candidate := range titlePatterns {
		if candidate.pattern.MatchString(lower) {
			return candidate.kind
		}
	}
	return fallback
}

var dateSuffix = regexp.MustCompile(`(?i)\s*(?:года|год|г\.?)$`)
var currencySuffix = regexp.MustCompile(`(?i)(?:руб\.?|р\.|₽)$`)

var russianMonths = []struct {
	prefix string
	num    string
}{
	{"январ", "01"}, {"феврал", "02"}, {"март", "03"}, {"апрел", "04"},
	{"ма", "05"}, {"июн", "06"}, {"июл", "07"}, {"август", "08"},
	{"сентябр", "09"}, {"октябр", "10"}, {"ноябр", "11"}, {"декабр", "12"},
}

func parseTextualRussianDate(s string) string {
	cleaned := strings.NewReplacer("«", " ", "»", " ", "\"", " ", "'", " ").Replace(strings.ToLower(s))
	parts := strings.Fields(cleaned)
	if len(parts) != 3 {
		return ""
	}
	day, monthWord, year := parts[0], parts[1], parts[2]
	month := ""
	for _, m := range russianMonths {
		if m.prefix == "ма" {
			if monthWord == "мая" || monthWord == "май" || monthWord == "мае" {
				month = m.num
				break
			}
			continue
		}
		if strings.HasPrefix(monthWord, m.prefix) {
			month = m.num
			break
		}
	}
	if month == "" {
		return ""
	}
	return day + "." + month + "." + year
}

func dateValue(value text) text {
	s := strings.TrimSpace(string(value))
	if s == "" {
		return ""
	}
	s = strings.TrimSpace(dateSuffix.ReplaceAllString(s, ""))
	if textual := parseTextualRussianDate(s); textual != "" {
		s = textual
	}
	layouts := []string{
		"2006-01-02", "2006.01.02", "2006/01/02",
		"2.1.2006", "2.1.06",
		"2/1/2006", "2/1/06",
		"02-01-2006", "2-1-2006",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, s); err == nil {
			if parsed.Year() >= 1990 && parsed.Year() <= 2100 {
				return text(parsed.Format("2006-01-02"))
			}
		}
	}
	return ""
}

// isAmbiguousDayMonth reports whether YYYY-MM-DD has both day<=12 and month<=12 with day!=month.
func isAmbiguousDayMonth(iso string) bool {
	if len(iso) != 10 || iso[4] != '-' || iso[7] != '-' {
		return false
	}
	month := iso[5:7]
	day := iso[8:10]
	return day >= "01" && day <= "12" && month >= "01" && month <= "12" && day != month
}

func stripNumericSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || r == '\u202f' || r == '\u2007' || r == '\u200b' || r == '\ufeff' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func numberValue(value text) (float64, error) {
	s := stripNumericSpaces(strings.TrimSpace(string(value)))
	s = currencySuffix.ReplaceAllString(s, "")
	lastComma := strings.LastIndexByte(s, ',')
	lastDot := strings.LastIndexByte(s, '.')
	switch {
	case lastComma >= 0 && lastDot >= 0:
		if lastComma > lastDot {
			s = strings.ReplaceAll(s, ".", "")
			s = strings.ReplaceAll(s, ",", ".")
		} else {
			s = strings.ReplaceAll(s, ",", "")
		}
	case lastComma >= 0:
		s = strings.ReplaceAll(s, ",", ".")
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("необходимо числовое значение вместо %q", value)
	}
	return n, nil
}

func moneyEqual(a, b float64) bool {
	return math.Abs(math.Round(a*100)-math.Round(b*100)) <= 1
}

func (d *document) normalize(kind string, orientation int) {
	d.Rotation = ((orientation % 360) + 360) % 360
	d.Number = cleanNumber(d.Number)
	if kind != "auto" {
		d.Kind = kind
	}
	if kindLabel(d.Kind) == "" || d.Kind == "auto" {
		d.Kind = "unknown"
	}
	if d.TargetDocument == "" {
		d.TargetDocument = kindTargetDoc(d.Kind, d.Title)
	}
	if d.Date != "" {
		if normalized := dateValue(d.Date); normalized != "" {
			d.Date = normalized
			if isAmbiguousDayMonth(string(normalized)) {
				d.SuspiciousDate = true
				if d.DateCandidate == "" {
					d.DateCandidate = normalized
				}
				d.addReview(text(fmt.Sprintf("Сомнительная дата (%s.%s.%s) — сверьте порядок дня и месяца",
					string(normalized)[8:10], string(normalized)[5:7], string(normalized)[0:4])))
			}
		} else {
			d.SuspiciousDate = true
			if d.DateCandidate == "" {
				d.DateCandidate = d.Date
			}
			d.addReview("Дата считана не полностью: " + d.Date)
			d.Date = ""
		}
	} else {
		d.SuspiciousDate = true
	}
	if d.Number == "" || d.Date == "" {
		d.addReview("Сверьте номер и дату")
	}
	if d.Items == nil {
		d.Items = []item{}
	}
	if d.Review == nil {
		d.Review = []text{}
	}
	if d.Kind != "invoice" {
		return
	}
	var sumCents float64
	complete := len(d.Items) != 0
	for index, row := range d.Items {
		quantity, qErr := numberValue(row.Quantity)
		price, pErr := numberValue(row.Price)
		amount, aErr := numberValue(row.Amount)
		if qErr != nil || pErr != nil || aErr != nil || !moneyEqual(quantity*price, amount) {
			d.addReview(text(fmt.Sprintf("Строка %d — сверить количество, цену и сумму", index+1)))
		}
		complete = complete && aErr == nil
		if aErr == nil {
			sumCents += math.Round(amount * 100)
		}
	}
	if len(d.Items) == 0 {
		d.addReview("Позиции накладной")
	}
	if total, err := numberValue(d.Total); complete && err == nil && math.Abs(math.Round(total*100)-sumCents) > 1 {
		d.addReview("Итог отличается от суммы строк")
	}
}

func (d document) validate() error {
	if d.Kind == "auto" || kindLabel(d.Kind) == "" {
		return errors.New("укажите допустимый вид документа")
	}
	if d.Rotation != 0 && d.Rotation != 90 && d.Rotation != 180 && d.Rotation != 270 {
		return errors.New("допустимые углы поворота: 0, 90, 180, 270")
	}
	return nil
}

func (d document) fingerprint() string {
	if d.Kind == "unknown" || d.Number == "" || dateValue(d.Date) == "" {
		return ""
	}
	n := strings.ToLower(strings.Join(strings.Fields(string(cleanNumber(d.Number))), ""))
	return strings.Join([]string{d.Kind, n, string(dateValue(d.Date))}, "|")
}
