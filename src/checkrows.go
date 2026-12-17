package main

import (
	"context"
	"image"
	"regexp"
	"strings"
)

const ledgerRowsPrompt = `Read the body of this Russian equipment transfer table. Read every visible equipment row, including the first and last, ignoring adjacent pages. The printed columns are name, quantity, serial number, inventory number, amount. Keep leading zeroes. Inventory numbers are numeric strings, not monetary values. Ignore handwriting outside the table and account codes. Return only JSON {"items":[{"name":"","quantity":"","serial_number":"","inventory_number":"","amount":""}]}. Copy each row once. Use an empty string if illegible.`

func reviewTransfer(ctx context.Context, photo image.Image, d *document) {
	var detailDoc document
	if ask(ctx, ledgerRowsPrompt, fit(crop(photo, 6, 35, 96, 94), 1650, 1650), 1600, &detailDoc, true) != nil {
		return
	}
	ids := map[text]bool{}
	for _, row := range d.Items {
		ids[row.Inventory] = true
	}
	var complete []item
	matches := 0
	used := map[text]bool{}
	for _, row := range detailDoc.Items {
		if len(row.Inventory) < 6 || !digits.MatchString(string(row.Inventory)) || used[row.Inventory] || row.Name == "" {
			continue
		}
		used[row.Inventory] = true
		if ids[row.Inventory] {
			matches++
		} else {
			row.Section = "Перепроверить"
		}
		complete = append(complete, row)
	}
	if matches >= 2 && matches == len(d.Items) && len(complete) > matches {
		d.Items = complete
		d.addReview("На увеличенном снимке есть дополнительные позиции. Сверьте строки «Перепроверить»")
	} else if len(d.Items) == 0 && len(complete) > 0 {
		d.Items = complete
		d.addReview("Таблица прочитана с фрагмента. Сверьте все позиции")
	} else if len(complete) != len(d.Items) || matches != len(d.Items) {
		d.addReview("Количество строк или инвентарные номера при повторном чтении отличаются")
	}
}

var suffixInventory = regexp.MustCompile(`(?i)\s+инв\.?\s*№?\s*([0-9]{5,})\s*$`)

func vetFields(doc *document) {
	if strings.HasPrefix(strings.ToUpper(string(doc.Organization)), "УТВЕРЖДАЮ") {
		doc.Organization = ""
	}
	for i := range doc.Items {
		x := &doc.Items[i]
		if m := suffixInventory.FindStringSubmatch(string(x.Name)); m != nil && text(m[1]) == x.Inventory {
			x.Name = text(strings.TrimSuffix(string(x.Name), m[0]))
		}
		inv, serial := string(x.Inventory), string(x.Serial)
		if doc.Kind == "modernization" && len(inv) >= 7 && len(inv) == len(serial) && digits.MatchString(inv) && digits.MatchString(serial) && inv[:4] == serial[:4] {
			if serial != inv {
				doc.addReview("Возможное исправление инв. № " + x.Inventory + " / " + x.Serial + ". Уточните оба поля")
				x.Inventory = ""
			}
			x.Serial = ""
		}
	}
}

var actHeadingNumber = regexp.MustCompile(`(?i)акт\s*№\s*([0-9]+(?:\s*[а-яa-z]\b)?)`)

func requireDateCheck(d *document) {
	if date := string(dateValue(d.Date)); len(date) == 10 && isAmbiguousDayMonth(date) {
		d.SuspiciousDate = true
		d.DateCandidate = text(date)
		msg := text("Сомнительная дата: сверьте день и месяц (" + date[8:] + "." + date[5:7] + "." + date[:4] + "). Проверьте по оригиналу")
		d.addReview(msg)
	}
	if d.Number == "" {
		if m := actHeadingNumber.FindStringSubmatch(string(d.Title)); m != nil {
			d.addReview("Номер в заголовке " + text(m[1]) + ". Проверьте также букву после номера")
		}
	}
}
