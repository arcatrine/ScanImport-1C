package main

import (
	"context"
	"fmt"
	"image"
	"math"
	"regexp"
	"strings"
)

const invoiceTablePrompt = `Прочитай реальные товарные строки в табличной части русскоязычной расходной накладной.
Многострочное название одной позиции объедини в одно поле. Игнорируй печатные заголовки граф, зачёркнутые пустые строки,
рукописные бухгалтерские пометки Дт или Кт и соседние листы. Переписывай видимые символы буквально без додумывания, сохраняй ведущие нули.
Верни только JSON {"items":[{"name":"","inventory_number":"","unit":"","quantity":"","price":"","amount":""}]}.`

const invoiceNumbersPrompt = `Прочитай только первую товарную строку этой русскоязычной накладной.
Перепиши инвентарный/номенклатурный номер (с ведущими нулями), единицу измерения, количество, цену и сумму этой строки.
Бухгалтерская пометка под таблицей не является товаром.
Верни только JSON {"inventory_number":"","unit":"","quantity":"","price":"","amount":""}.`

const invoiceNamePrompt = `Прочитай наименование товара в первой строке под заголовком «Наименование».
Включи следующую строку только если она продолжает то же название в той же ячейке. Неразборчивые символы замени на ?.
Никогда не копируй заголовок столбца. Верни только JSON {"name":""}.`

const splitDatePrompt = `Read the date directly under the centered Russian act title.
Read day on the left, month in the middle, and the four-digit year on the right separately.
Ignore the approval stamp and any date next to it. Use empty strings for unreadable digits.
Return JSON {"day":"","month":"","year":""}.`

const writeoffLedgerPrompt = `Прочитай табличную часть русскоязычного акта о списании основных средств или НМА (ОС-4, ОС-4а, ОС-4б).
Для каждого списываемого объекта извлеки наименование, инвентарный номер (строго сохраняя ведущие нули), заводской/серийный номер,
количество и первоначальную (балансовую) стоимость, а также дату составления акта, если она указана в таблице шапки.
Неполную дату оставь пустой. Не включай строки бухгалтерских проводок (Дт/Кт).
Верни только JSON {"date":"","items":[{"name":"","inventory_number":"","serial_number":"","quantity":"","amount":""}]}.`

const writeoffBodyPrompt = `Прочитай текстовые и рукописные поля русскоязычного акта о списании ОС/НМА.
Извлеки наименование или марку/модель объекта, сумму начисленной амортизации (износа),
строку «Причина списания» и текст «Заключение комиссии». Не используй номер двигателя, шасси или паспорта как инвентарный номер.
Неясные поля оставь пустыми. Верни только JSON {"name":"","depreciation":"","reason":"","conclusion":""}.`

func (d *document) addReview(message text) {
	if message == "" {
		return
	}
	for _, existing := range d.Review {
		if existing == message {
			return
		}
	}
	d.Review = append(d.Review, message)
}

func detail(ctx context.Context, photo image.Image, prompt string, out any, left, top, right, bottom int) bool {
	return ask(ctx, prompt, fit(crop(photo, left, top, right, bottom), 1500, 1400), 900, out, true) == nil
}

func normalizedText(value text) string {
	s := strings.ToLower(strings.Join(strings.Fields(string(value)), " "))
	return strings.Trim(s, "\t .,;:")
}

func agreedText(values ...text) text {
	seen := make(map[string]bool)
	for _, value := range values {
		key := normalizedText(value)
		if key == "" || strings.Contains(key, "?") {
			continue
		}
		if seen[key] {
			return value
		}
		seen[key] = true
	}
	return ""
}

func fallbackCleanText(values ...text) text {
	for _, value := range values {
		key := normalizedText(value)
		if key != "" && !strings.Contains(key, "?") {
			return value
		}
	}
	return ""
}

func consistentText(values ...text) text {
	var first text
	count := 0
	for _, value := range values {
		if normalizedText(value) == "" {
			continue
		}
		if strings.Contains(string(value), "?") || first != "" && normalizedText(first) != normalizedText(value) {
			return ""
		}
		first = value
		count++
	}
	if count < 2 {
		return ""
	}
	return first
}

func agreedNumber(values ...text) text {
	var seen []float64
	for _, value := range values {
		number, err := numberValue(value)
		if err != nil {
			continue
		}
		for _, prior := range seen {
			if math.Abs(prior-number) < .0001 {
				return value
			}
		}
		seen = append(seen, number)
	}
	return ""
}

func fallbackNumber(values ...text) text {
	for _, value := range values {
		if _, err := numberValue(value); err == nil {
			return value
		}
	}
	return ""
}

func isProduct(row item) bool {
	name := normalizedText(row.Name)
	if name == "z" || name == "дт" || name == "кт" || name == "итого" || name == "всего" {
		return false
	}
	if row.Inventory != "" || row.Serial != "" {
		return true
	}
	qty, qerr := numberValue(row.Quantity)
	amount, aerr := numberValue(row.Amount)
	return name != "" && (qerr == nil && qty > 0 || aerr == nil && amount > 0)
}

func validProductName(value text) text {
	switch normalizedText(value) {
	case "наименование", "инвентарный номер", "название", "товар", "номер", "z":
		return ""
	}
	return value
}

func sameLine(first, second item) bool {
	if first.Inventory != "" && first.Inventory == second.Inventory {
		return true
	}
	if first.Serial != "" && first.Serial == second.Serial {
		return true
	}
	fName := normalizedText(validProductName(first.Name))
	sName := normalizedText(validProductName(second.Name))
	if fName != "" && fName == sName {
		if agreedNumber(first.Amount, second.Amount) != "" || agreedNumber(first.Quantity, second.Quantity) != "" {
			return true
		}
	}
	return false
}

func reconcileTextField(doc *document, rowIndex int, title string, mandatory bool, candidates ...text) text {
	if agreed := agreedText(candidates...); agreed != "" {
		return agreed
	}
	best := fallbackCleanText(candidates...)
	if best != "" || mandatory {
		doc.addReview(text(fmt.Sprintf("Строка %d — подтвердите %s по фото", rowIndex+1, title)))
	}
	return best
}

func reconcileUnitField(doc *document, rowIndex int, candidates ...text) text {
	if agreed := consistentText(candidates...); agreed != "" {
		return agreed
	}
	best := fallbackCleanText(candidates...)
	if best != "" {
		doc.addReview(text(fmt.Sprintf("Строка %d — подтвердите единицу измерения по фото", rowIndex+1)))
	}
	return best
}

func reconcileNumberField(doc *document, rowIndex int, title string, mandatory bool, candidates ...text) text {
	if agreed := agreedNumber(candidates...); agreed != "" {
		return agreed
	}
	best := fallbackNumber(candidates...)
	hasAny := false
	for _, c := range candidates {
		if normalizedText(c) != "" {
			hasAny = true
			break
		}
	}
	if best != "" || hasAny || mandatory {
		doc.addReview(text(fmt.Sprintf("Строка %d — подтвердите %s по фото", rowIndex+1, title)))
	}
	return best
}

func verifyInvoice(ctx context.Context, photo image.Image, doc *document) {
	rows := make([]item, 0, len(doc.Items))
	for _, row := range doc.Items {
		if isProduct(row) {
			rows = append(rows, row)
		} else {
			doc.addReview("Строка без признаков товарной позиции исключена. Сверьте количество строк с фото")
		}
	}
	var zoom document
	if !detail(ctx, photo, invoiceTablePrompt, &zoom, 8, 20, 94, 86) || len(zoom.Items) == 0 {
		doc.Items = rows
		doc.addReview("Табличная часть требует сверки с фото")
		clearInconsistentTotal(doc)
		return
	}
	if len(rows) == 0 {
		for _, row := range zoom.Items {
			if isProduct(row) {
				rows = append(rows, row)
			}
		}
		doc.addReview("Товарные строки получены только с увеличенного фрагмента. Сверьте их с фото")
		doc.Items = rows
		clearInconsistentTotal(doc)
		return
	}
	unmatched := false
	var focusedNumbers, focusedName item
	if len(rows) == 1 {
		detail(ctx, photo, invoiceNumbersPrompt, &focusedNumbers, 42, 23, 92, 56)
		detail(ctx, photo, invoiceNamePrompt, &focusedName, 10, 25, 48, 52)
	}
	used := make([]bool, len(zoom.Items))
	for index := range rows {
		row := &rows[index]
		var other item
		matched := false
		for i, candidate := range zoom.Items {
			if !used[i] && isProduct(candidate) && sameLine(*row, candidate) {
				used[i] = true
				other = candidate
				matched = true
				break
			}
		}
		if !matched && len(rows) == 1 {
			for i, candidate := range zoom.Items {
				if !used[i] && isProduct(candidate) {
					used[i] = true
					other = candidate
					matched = true
					break
				}
			}
		}
		if !matched && len(rows) != 1 {
			unmatched = true
			doc.addReview(text(fmt.Sprintf("Строка %d — не подтверждена на фрагменте таблицы, сверьте с фото", index+1)))
			continue
		}
		row.Name = reconcileTextField(doc, index, "наименование", true,
			validProductName(row.Name), validProductName(other.Name), validProductName(focusedName.Name))
		row.Inventory = reconcileTextField(doc, index, "инвентарный номер", false,
			row.Inventory, other.Inventory, focusedNumbers.Inventory)
		row.Unit = reconcileUnitField(doc, index, row.Unit, other.Unit, focusedNumbers.Unit)
		row.Quantity = reconcileNumberField(doc, index, "количество", true,
			row.Quantity, other.Quantity, focusedNumbers.Quantity)
		row.Price = reconcileNumberField(doc, index, "цену", false,
			row.Price, other.Price, focusedNumbers.Price)
		row.Amount = reconcileNumberField(doc, index, "сумму", true,
			row.Amount, other.Amount, focusedNumbers.Amount)
	}
	for index, candidate := range zoom.Items {
		if !used[index] && isProduct(candidate) {
			unmatched = true
		}
	}
	if unmatched {
		doc.addReview("Фрагмент таблицы и целый лист дали разный состав строк. Сверьте все позиции")
	}
	doc.Items = rows
	clearInconsistentTotal(doc)
}

func clearInconsistentTotal(doc *document) {
	if doc.Total == "" || len(doc.Items) == 0 {
		return
	}
	total, err := numberValue(doc.Total)
	if err != nil {
		doc.Total = ""
		doc.addReview("Итог не удалось прочитать как число")
		return
	}
	var sumCents float64
	for _, row := range doc.Items {
		amount, err := numberValue(row.Amount)
		if err != nil {
			return
		}
		sumCents += math.Round(amount * 100)
	}
	if math.Abs(math.Round(total*100)-sumCents) > 1 {
		doc.Total = ""
		doc.addReview("Итог на фото не подтверждён суммой строк")
	}
}

type splitDate struct{ Day, Month, Year text }

var digits = regexp.MustCompile(`^[0-9]+$`)

func (d splitDate) date() text {
	if len(d.Year) != 4 || len(d.Day) > 2 || len(d.Month) > 2 || !digits.MatchString(string(d.Day)) ||
		!digits.MatchString(string(d.Month)) || !digits.MatchString(string(d.Year)) {
		return ""
	}
	return dateValue(d.Day + "." + d.Month + "." + d.Year)
}

func verifyModernizationDate(ctx context.Context, photo image.Image, doc *document, fullDate, headerDate text) {
	var first, second splitDate
	top := pageTop(photo)
	detail(ctx, photo, splitDatePrompt, &first, 26, top+10, 69, top+24)
	detail(ctx, photo, splitDatePrompt, &second, 23, top+12, 66, top+26)
	confirmed := confirmedActDate(first.date(), second.date(), fullDate, headerDate)
	if confirmed == "" {
		doc.SuspiciousDate = true
		if doc.DateCandidate == "" {
			doc.DateCandidate = fallbackCleanText(first.date(), second.date(), headerDate, fullDate)
		}
		doc.addReview("Дата акта под заголовком не подтверждена")
	}
	doc.Date = confirmed
}

func confirmedActDate(first, second, fullDate, headerDate text) text {
	if first == "" || second == "" {
		return ""
	}
	return consistentText(first, second, fullDate, headerDate)
}

func pageTop(photo image.Image) int {
	b := photo.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return 0
	}
	streak := 0
	for y := 0; y <= 23; y++ {
		light := 0
		for x := 22; x < 78; x++ {
			r, g, bl, _ := photo.At(b.Min.X+x*b.Dx()/100, b.Min.Y+y*b.Dy()/100).RGBA()
			if min(r, g, bl) > 22500 && max(r, g, bl)-min(r, g, bl) < 15000 {
				light++
			}
		}
		if light < 32 {
			streak = 0
			continue
		}
		streak++
		if streak == 4 {
			return y - 3
		}
	}
	return 0
}

func verifyWriteoff(ctx context.Context, photo image.Image, doc *document) {
	cleanedItems := make([]item, 0, len(doc.Items))
	for _, row := range doc.Items {
		if isProduct(row) || validProductName(row.Name) != "" {
			cleanedItems = append(cleanedItems, row)
		}
	}
	doc.Items = cleanedItems

	var ledger struct {
		Date  text   `json:"date"`
		Items []item `json:"items"`
	}
	var body struct {
		Name         text `json:"name"`
		Depreciation text `json:"depreciation"`
		Reason       text `json:"reason"`
		Conclusion   text `json:"conclusion"`
	}
	hasLedger := detail(ctx, photo, writeoffLedgerPrompt, &ledger, 8, 28, 96, 66)
	hasBody := detail(ctx, photo, writeoffBodyPrompt, &body, 10, 38, 95, 86)

	if hasBody {
		if _, err := numberValue(body.Depreciation); err == nil {
			doc.Depreciation = body.Depreciation
		}
		if body.Reason != "" {
			doc.Reason = body.Reason
		}
		if body.Conclusion != "" {
			doc.Conclusion = body.Conclusion
		}
	}

	if hasLedger && len(ledger.Items) > 0 {
		validLedger := make([]item, 0, len(ledger.Items))
		for _, row := range ledger.Items {
			if isProduct(row) || validProductName(row.Name) != "" {
				validLedger = append(validLedger, row)
			}
		}
		switch {
		case len(doc.Items) == 0 && len(validLedger) > 0:
			if len(validLedger) == 1 && validLedger[0].Name == "" && validProductName(body.Name) != "" {
				validLedger[0].Name = body.Name
			}
			doc.Items = validLedger
			doc.addReview("Сверьте объекты списания и стоимость по табличной части")
		case len(doc.Items) == 1 && len(validLedger) == 1:
			cur := &doc.Items[0]
			other := validLedger[0]
			cur.Name = reconcileTextField(doc, 0, "наименование", false,
				validProductName(cur.Name), validProductName(other.Name), validProductName(body.Name))
			cur.Inventory = reconcileTextField(doc, 0, "инвентарный номер", false, cur.Inventory, other.Inventory)
			if cur.Serial == "" {
				cur.Serial = other.Serial
			}
			cur.Amount = reconcileNumberField(doc, 0, "первоначальную стоимость", false, cur.Amount, other.Amount)
			doc.addReview("Сверьте инвентарный номер и первоначальную стоимость по табличной части")
		case len(validLedger) > 0 && len(doc.Items) != len(validLedger):
			doc.addReview("Табличная часть и полный снимок дали разное число списываемых объектов. Сверьте строки")
		}
	}

	d1, d2 := dateValue(doc.Date), dateValue(ledger.Date)
	switch {
	case d1 != "" && d2 != "" && d1 == d2:
		doc.Date = d1
	case d1 != "" && d2 != "" && d1 != d2:
		doc.DateCandidate = d1
		doc.Date = ""
		doc.SuspiciousDate = true
		doc.addReview("Полная дата составления акта расходится между шапкой и таблицей")
	case d1 != "":
		doc.Date = d1
		doc.SuspiciousDate = true
		doc.addReview("Проверьте дату составления акта по фото")
	case d2 != "":
		doc.Date = d2
		doc.SuspiciousDate = true
		doc.addReview("Проверьте дату составления акта по фото")
	default:
		doc.Date = ""
		doc.SuspiciousDate = true
		doc.addReview("Полная дата составления акта не подтверждена")
	}

	if doc.Conclusion != "" || doc.Reason != "" {
		doc.addReview("Сверьте рукописную причину списания и заключение комиссии")
	}
}
