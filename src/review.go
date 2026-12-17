package main

import (
	"context"
	"image"
	"regexp"
	"strings"
)

const centerPrompt = `Прочти заголовок акта в центре фото и дату под ним. Ответь только JSON {"title":"","number":"","date":""}. В title скопируй вид акта полностью, включая вторую строку после слова "Акт". В number только цифры и суффикс после № (сохраняя ведущие нули). В date дата документа ДД.ММ.ГГГГ, в том числе рукописная. Не бери дату из печати, утверждения или приказа. Пропуски оставь пустыми.`

var actNumberPattern = regexp.MustCompile(`(?i)^\s*(?:акт\s*)?(?:№|[nн]\.?o?|#)\s*([0-9]+)\s*([а-яa-z]?)\s*$`)
var bareActWordPattern = regexp.MustCompile(`(?i)^\s*акт\s+([0-9]+)\s*([а-яa-z]?)\s*$`)
var simpleNumberSuffix = regexp.MustCompile(`(?i)^\s*([0-9]+)\s*([а-яa-z]?)\s*$`)
var genericNumberPrefix = regexp.MustCompile(`(?i)^(?:№\s*|[nн]\.?\s+|#\s*)([\pL\d])`)

var journal = regexp.MustCompile(`(?i)журнал\s*[-–—]?\s*ордер|оборотно.сальдов`)
var transfer = regexp.MustCompile(`(?i)при[её]м[ак]?\s*[-–— ]?\s*передач|передал[аи]?.*принял`)
var hasAmount = regexp.MustCompile(`^[0-9]+[.,][0-9]{2}$`)

// cleanNumber strips prefixes like "Акт №", "№", "N " while strictly preserving all leading zeros and letter suffixes.
func cleanNumber(v text) text {
	s := strings.TrimSpace(string(v))
	if s == "" {
		return ""
	}
	if m := actNumberPattern.FindStringSubmatch(s); m != nil {
		return text(m[1] + m[2])
	}
	if m := bareActWordPattern.FindStringSubmatch(s); m != nil {
		return text(m[1] + m[2])
	}
	if m := simpleNumberSuffix.FindStringSubmatch(s); m != nil {
		return text(m[1] + m[2])
	}
	return text(strings.TrimSpace(genericNumberPrefix.ReplaceAllString(s, "$1")))
}

func verifyCenter(ctx context.Context, photo image.Image, head document, doc *document, kind string) {
	if kind == "auto" && (journal.MatchString(string(head.Title)) || journal.MatchString(string(doc.Title))) {
		doc.Kind = "unknown"
		doc.Items = nil
		doc.Date = ""
		doc.SuspiciousDate = true
		doc.Total = ""
		doc.addReview("Сводный журнал. Не переносите его как первичный акт.")
		return
	}
	if doc.Kind == "invoice" || doc.Kind == "requisition" || doc.Kind == "requisition_0315006" || doc.Kind == "materials_receipt" {
		return
	}
	var center document
	top := pageTop(photo)
	if !detail(ctx, photo, centerPrompt, &center, 17, top+8, 76, top+30) {
		doc.addReview("Сверьте шапку на снимке")
		return
	}
	title := string(center.Title)
	if kind == "auto" {
		if v := classify(center.Title, ""); v != "" {
			doc.Kind = v
		} else if transfer.MatchString(title) || transfer.MatchString(string(doc.Notes)) {
			doc.Kind = "asset_transfer"
			doc.addReview("Акт приёма-передачи. Уточните, перемещение это или поступление")
		}
	}
	if strings.Contains(strings.ToLower(title), "акт") {
		doc.Title = center.Title
	}
	reconcileNumbers(doc, center.Number)
	date := dateValue(center.Date)
	if date != "" {
		if old := dateValue(doc.Date); old != "" && old != date {
			doc.DateCandidate = old
			doc.Date = ""
			doc.SuspiciousDate = true
			doc.addReview("Разные даты в шапке акта (" + old + " / " + date + ")")
		} else if old == "" {
			doc.DateCandidate = date
			doc.SuspiciousDate = true
			doc.addReview("Вариант даты под заголовком " + date + ". Подтвердите вручную")
		}
	}
}

func cleanDoc(d *document) {
	if d.Kind == "modernization" {
		d.addReview("Сверьте исправления номера от руки. Выберите только нужные строки до или после замены")
		for i := range d.Items {
			x := &d.Items[i]
			if digits.MatchString(string(x.Unit)) && x.Quantity == "" {
				x.Quantity = x.Unit
				x.Unit = ""
				d.addReview("Проверьте количества в таблице комплектующих")
			}
		}
	}
	if d.Kind == "asset_transfer" {
		for i := range d.Items {
			x := &d.Items[i]
			if hasAmount.MatchString(string(x.Serial)) {
				x.Serial = ""
				d.addReview("Проверьте серийные номера")
			}
		}
		clearInconsistentTotal(d)
		d.addReview("Пересчитайте строки и сравните инвентарные номера")
	}
	if d.Kind == "asset_writeoff" {
		if digits.MatchString(string(d.Reason)) {
			d.Reason = ""
		}
		if digits.MatchString(string(d.Conclusion)) {
			d.Conclusion = ""
		}
		if digits.MatchString(string(d.Depreciation)) && len(d.Depreciation) < 2 {
			d.Depreciation = ""
		}
	}
}

func recoverAsset(ctx context.Context, photo image.Image, doc *document) {
	var asset item
	if doc.Kind == "modernization" && len(doc.Items) == 0 {
		ok := detail(ctx, photo, "Read the first equipment row below Наименование in the До замены table. The inventory number is in the rightmost column, not the serial number. Preserve all leading zeroes. Copy the equipment name and inventory number. Use empty values when unclear. Return just JSON {\"name\":\"\",\"inventory_number\":\"\",\"serial_number\":\"\"}.", &asset, 9, 38, 97, 70)
		if ok && (asset.Name != "" || asset.Inventory != "") {
			asset.Section = "Основной объект"
			doc.Items = []item{asset}
			doc.addReview("Проверьте основной объект. Комплектующие внесите вручную")
		}
	}
	if doc.Kind == "asset_writeoff" && len(doc.Items) == 1 && doc.Items[0].Name == "" {
		ok := detail(ctx, photo, "Найди подчёркнутое наименование объекта перед инв. № в строке под словами произвела осмотр. Не включай номер. Верни только JSON {\"name\":\"\"}. Если наименования нет, оставь пустую строку.", &asset, 6, 42, 84, 70)
		if ok && len([]rune(asset.Name)) >= 3 && len([]rune(asset.Name)) < 120 {
			doc.Items[0].Name = asset.Name
		}
	}
}

const modernPrompt = `Прочти акт модернизации. Главный объект это блок или оборудование с инвентарным номером. Прочти номер акта и дату под словом модернизации. Скопируй наименование и серийный номер основного объекта, а также строки комплектующих. Разделы до замены и после замены укажи раздельно. Пропускай зачеркнутые значения. Сохраняй ведущие нули и чтение цифр по колонкам. Не добавляй сведения с соседней страницы. Верни только JSON {"kind":"modernization","title":"","number":"","date":"","organization":"","items":[{"section":"","name":"","inventory_number":"","serial_number":"","quantity":""}]}. Используй пустые строки для нечитаемых данных.`

func reconcileNumbers(doc *document, second text) {
	a, b := cleanNumber(doc.Number), cleanNumber(second)
	doc.Number = a
	if b != "" && a != "" && !strings.EqualFold(string(a), string(b)) {
		doc.Number = ""
		doc.addReview("Номер прочитан по-разному (" + a + " / " + b + "). Уточните по фото")
	} else if a == "" && b != "" {
		doc.Number = b
		doc.addReview("Сверьте номер из фрагмента шапки")
	}
}
