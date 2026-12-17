package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/rwcarlsen/goexif/exif"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

//go:embed prompts/prompt.txt
var documentPrompt string

//go:embed prompts/header_prompt.txt
var headerPrompt string

//go:embed prompts/invoice_prompt.txt
var invoicePrompt string

const writeoffPrompt = `На фото акт о списании основных средств или НМА (ОС-4, ОС-4а, ОС-4б).
Извлеки заголовок, номер (с ведущими нулями) и дату составления акта, организацию, сумму износа и данные всех списываемых объектов.
В notes запиши причину списания и заключение комиссии, если они читаются. Учитывай печатные и рукописные поля.
Если значение не видно, оставь пустую строку. Каждый списываемый объект — отдельная строка в items.
Строки бухгалтерских проводок (Дт/Кт) не считаются отдельными объектами.
Верни только JSON {"kind":"asset_writeoff","title":"","number":"","date":"","organization":"","total":"",
"notes":"","depreciation":"","reason":"","conclusion":"",
"items":[{"name":"","inventory_number":"","serial_number":"","unit":"","quantity":"","price":"","amount":""}],"review":[]}.`

const datePrompt = `Найди дату расходной накладной в шапке. День и месяц могут быть записаны от руки,
год может быть частично напечатан и дописан. Прочитай все четыре цифры года. Верни только JSON
{"date":"DD.MM.YYYY"}. Если дата отсутствует или цифры закрыты, верни {"date":""}.`

type recognizer struct {
	mu        sync.Mutex
	session   *orientationSession
	modelPath string
	dllPath   string
}

func (r *recognizer) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != nil {
		r.session.close()
		r.session = nil
	}
}

func (r *recognizer) start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startLocked()
}

func (r *recognizer) startLocked() error {
	if r.session != nil {
		return nil
	}
	var err error
	r.session, err = openOrientation(r.dllPath, r.modelPath)
	return err
}

func loadPhoto(content []byte) (image.Image, error) {
	photo, _, err := image.Decode(bytes.NewReader(content))
	if err != nil {
		return nil, err
	}
	if meta, err := exif.Decode(bytes.NewReader(content)); err == nil {
		if tag, err := meta.Get(exif.Orientation); err == nil {
			if value, err := tag.Int(0); err == nil {
				angles := [9]int{0, 0, 0, 180, 180, 270, 270, 90, 90}
				if value >= 2 && value <= 8 {
					return rotate(photo, angles[value], value == 2 || value == 4 || value == 5 || value == 7), nil
				}
			}
		}
	}
	return photo, nil
}

func rotate(photo image.Image, angle int, mirror bool) image.Image {
	angle = ((angle % 360) + 360) % 360
	if angle == 0 && !mirror {
		return photo
	}
	b := photo.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return photo
	}
	src, ok := photo.(*image.NRGBA)
	srcMinX, srcMinY := 0, 0
	if ok {
		srcMinX, srcMinY = b.Min.X, b.Min.Y
	} else {
		src = image.NewNRGBA(image.Rect(0, 0, w, h))
		draw.Draw(src, src.Bounds(), photo, b.Min, draw.Src)
	}
	width, height := w, h
	if angle == 90 || angle == 270 {
		width, height = h, w
	}
	output := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		rowOffset := y * output.Stride
		for x := range width {
			px, py := x, y
			if mirror {
				px = width - 1 - x
			}
			switch angle {
			case 90:
				px, py = w-1-y, px
			case 180:
				px, py = w-1-px, h-1-y
			case 270:
				px, py = y, h-1-px
			}
			si := src.PixOffset(px+srcMinX, py+srcMinY)
			di := rowOffset + x*4
			copy(output.Pix[di:di+4], src.Pix[si:si+4])
		}
	}
	return output
}

func scale(photo image.Image, width, height int, scaler draw.Scaler) *image.NRGBA {
	output := image.NewNRGBA(image.Rect(0, 0, width, height))
	scaler.Scale(output, output.Bounds(), photo, photo.Bounds(), draw.Src, nil)
	return output
}

func fit(photo image.Image, width, height int) image.Image {
	b := photo.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return photo
	}
	ratio := min(float64(width)/float64(b.Dx()), float64(height)/float64(b.Dy()))
	if ratio >= 1 {
		return photo
	}
	return scale(photo, max(1, int(math.Round(float64(b.Dx())*ratio))),
		max(1, int(math.Round(float64(b.Dy())*ratio))), draw.CatmullRom)
}

func (r *recognizer) orientation(ctx context.Context, photo image.Image) (int, error) {
	b := photo.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return 0, errors.New("пустое изображение")
	}
	const size = 224
	ratio := 256 / float64(min(b.Dx(), b.Dy()))
	targetW := max(size, min(4096, int(math.Round(float64(b.Dx())*ratio))))
	targetH := max(size, min(4096, int(math.Round(float64(b.Dy())*ratio))))
	resized := scale(photo, targetW, targetH, draw.BiLinear)
	x, y := (resized.Bounds().Dx()-size)/2, (resized.Bounds().Dy()-size)/2
	values := make([]float32, 3*size*size)
	mean, std := [3]float32{.485, .456, .406}, [3]float32{.229, .224, .225}
	for row := range size {
		for col := range size {
			pixel := resized.NRGBAAt(x+col, y+row)
			channels := [3]uint8{pixel.R, pixel.G, pixel.B}
			for c, value := range channels {
				values[c*size*size+row*size+col] = (float32(value)/255 - mean[c]) / std[c]
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.startLocked(); err != nil {
		return 0, err
	}
	scores, err := r.session.run(values)
	if err != nil {
		return 0, err
	}
	best := 0
	for i, score := range scores {
		if score > scores[best] {
			best = i
		}
	}
	return best * 90, nil
}

func decodeModelJSON(content string, output any) bool {
	candidates := []string{content}
	if endThink := strings.LastIndex(content, "</think>"); endThink >= 0 {
		candidates = []string{content[endThink+len("</think>"):], content}
	}
	var lastWrongType *json.UnmarshalTypeError
	for _, candidate := range candidates {
		for offset := 0; offset < len(candidate); {
			rel := strings.IndexByte(candidate[offset:], '{')
			if rel < 0 {
				break
			}
			pos := offset + rel
			err := json.NewDecoder(strings.NewReader(candidate[pos:])).Decode(output)
			if err == nil {
				return true
			}
			var wrongType *json.UnmarshalTypeError
			if errors.As(err, &wrongType) {
				lastWrongType = wrongType
			}
			offset = pos + 1
		}
	}
	if lastWrongType != nil {
		if doc, ok := output.(*document); ok {
			doc.addReview(text("Проверьте поле " + lastWrongType.Field))
			return true
		}
	}
	return false
}

func ask(ctx context.Context, prompt string, photo image.Image, tokens int, output any, strict bool) error {
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, photo, &jpeg.Options{Quality: 91}); err != nil {
		return err
	}
	request := map[string]any{
		"model": "photo-ocr", "temperature": 0, "max_tokens": tokens, "repeat_penalty": 1.07,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buffer.Bytes())}},
			map[string]any{"type": "text", "text": prompt},
		}}},
	}
	if strict {
		request["response_format"] = map[string]string{"type": "json_object"}
	}
	var response struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct{ Content string }
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := fetchJSON(ctx, "POST", "/v1/chat/completions", request, &response); err != nil {
		return fmt.Errorf("локальное распознавание: %w", err)
	}
	if len(response.Choices) == 0 {
		return fmt.Errorf("распознаватель вернул пустой ответ")
	}
	choice := response.Choices[0]
	if decodeModelJSON(choice.Message.Content, output) {
		return nil
	}
	if choice.Finish == "length" {
		return fmt.Errorf("распознанные данные превысили максимальный размер ответа")
	}
	return fmt.Errorf("распознаватель вернул неполные данные")
}

func (r *recognizer) recognize(ctx context.Context, content []byte, kind string, manual *int) (document, error) {
	photo, err := loadPhoto(content)
	if err != nil {
		return document{}, err
	}
	var angle int
	var rotateWarn text
	if manual == nil {
		angle, err = r.orientation(ctx, photo)
		if err != nil {
			if ctx.Err() != nil {
				return document{}, ctx.Err()
			}
			angle = 0
			rotateWarn = "Автоповорот недоступен — проверьте ориентацию снимка"
		}
	} else {
		angle = *manual
	}
	upright := rotate(photo, angle, false)
	photo = fit(upright, 1800, 1800)
	headPhoto := crop(photo, 4, 0, 96, 45)
	var head document
	_ = ask(ctx, headerPrompt, headPhoto, 340, &head, true)
	if journal.MatchString(string(head.Title)) && kind == "auto" {
		head.Kind = "unknown"
		head.Date = ""
		head.SuspiciousDate = true
		head.Review = []text{"Сводный журнал. Не переносите его как первичный акт."}
		head.normalize(kind, angle)
		return head, nil
	}
	detected := kind
	if kind == "auto" {
		detected = classify(head.Title, "unknown")
	}
	prompt := documentPrompt
	tokens := 2600
	switch {
	case detected == "modernization":
		prompt = modernPrompt
		tokens = 1950
	case detected == "invoice":
		prompt = invoicePrompt
		tokens = 2000
	case detected == "asset_writeoff":
		prompt = writeoffPrompt
		tokens = 1400
	case kind != "auto":
		prompt += "\nОбрабатываемый вид документа: " + kindLabel(kind) + " (" + kind + ")."
	}
	var result document
	if err := ask(ctx, prompt, photo, tokens, &result, true); err != nil {
		if head.Title == "" {
			return document{}, err
		}
		result = document{Review: []text{"Распознана шапка. Проверьте строки таблицы по фото."}}
	} else if len(result.Review) != 0 {
		existing := append([]text(nil), result.Review...)
		result.Review = nil
		for _, item := range existing {
			if trimmed := text(strings.TrimSpace(string(item))); trimmed != "" {
				result.addReview(trimmed)
			}
		}
	}
	if rotateWarn != "" {
		result.addReview(rotateWarn)
	}
	if head.Title != "" {
		result.Kind = classify(head.Title, classify(result.Title, result.Kind))
		result.Title = head.Title
	}
	headNum := cleanNumber(head.Number)
	resNum := cleanNumber(result.Number)
	if headNum != "" {
		if resNum != "" && !strings.EqualFold(string(resNum), string(headNum)) {
			result.addReview("Сверьте номер по фото (" + headNum + " / " + resNum + ")")
		}
		result.Number = headNum
	} else if resNum != "" {
		result.Number = resNum
	}
	primary, secondary := dateValue(result.Date), dateValue(head.Date)
	switch {
	case primary != "" && secondary != "" && primary != secondary:
		result.DateCandidate = secondary
		result.SuspiciousDate = true
		result.addReview("Дата распознана по-разному в шапке и на полном фото")
		result.Date = ""
		if detected == "invoice" {
			var focused document
			if err := ask(ctx, datePrompt, crop(photo, 46, 0, 92, 28), 100, &focused, true); err == nil {
				read := dateValue(focused.Date)
				if read == primary || read == secondary {
					result.Date = read
				}
			}
		}
	case secondary != "":
		result.Date = secondary
	case primary == "" && head.Date != "":
		result.Date = head.Date
	}
	if kind != "auto" {
		result.Kind = kind
	}
	verifyCenter(ctx, upright, head, &result, kind)
	switch result.Kind {
	case "invoice":
		verifyInvoice(ctx, upright, &result)
	case "modernization":
		verifyModernizationDate(ctx, upright, &result, primary, secondary)
	case "asset_writeoff":
		verifyWriteoff(ctx, upright, &result)
	}
	recoverAsset(ctx, upright, &result)
	if result.Kind == "asset_transfer" {
		reviewTransfer(ctx, upright, &result)
	}
	vetFields(&result)
	cleanDoc(&result)
	requireDateCheck(&result)
	result.normalize(kind, angle)
	return result, nil
}

func crop(photo image.Image, left, top, right, bottom int) image.Image {
	b := photo.Bounds()
	x, y := b.Dx(), b.Dy()
	area := image.Rect(
		b.Min.X+x*max(0, min(100, left))/100,
		b.Min.Y+y*max(0, min(100, top))/100,
		b.Min.X+x*max(0, min(100, right))/100,
		b.Min.Y+y*max(0, min(100, bottom))/100,
	)
	if area.Empty() {
		return photo
	}
	result := image.NewRGBA(image.Rect(0, 0, area.Dx(), area.Dy()))
	draw.Draw(result, result.Bounds(), photo, area.Min, draw.Src)
	return result
}
