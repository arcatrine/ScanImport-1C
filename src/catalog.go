package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const maxNumberStemRunes = 64

var unsafeFilenameChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)
var leadingZeroDigits = regexp.MustCompile(`^0+([0-9])`)
var windowsReservedNames = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[1-9]|lpt[1-9])$`)

// sanitizeNumberFileStem keeps leading zeros and letters intact, replaces path-unsafe characters,
// guards Windows reserved device names, and caps length in runes.
func sanitizeNumberFileStem(num text) string {
	raw := strings.TrimSpace(string(num))
	if raw == "" {
		return ""
	}
	cleaned := unsafeFilenameChars.ReplaceAllString(raw, "-")
	cleaned = strings.Join(strings.Fields(cleaned), "_")
	cleaned = strings.Trim(cleaned, " .")
	if cleaned == "" {
		return ""
	}
	if runes := []rune(cleaned); len(runes) > maxNumberStemRunes {
		cleaned = strings.Trim(string(runes[:maxNumberStemRunes]), " .")
	}
	if windowsReservedNames.MatchString(cleaned) {
		cleaned = "_" + cleaned
	}
	return cleaned
}

// canonicalNumberKey normalizes number comparison (e.g. "001" and "1" share key "1", "0321а" and "321а" share "321а")
// while preserving the original string with leading zeros inside the JSON and filename.
func canonicalNumberKey(num text) string {
	s := strings.ToLower(strings.Join(strings.Fields(string(cleanNumber(num))), ""))
	if s == "" {
		return ""
	}
	for strings.HasPrefix(s, "0") && len(s) > 1 && s[1] >= '0' && s[1] <= '9' {
		s = leadingZeroDigits.ReplaceAllString(s, "$1")
	}
	return s
}

func parseFlexibleDocJSON(raw []byte) (document, error) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var wrapped struct {
		Hash string    `json:"hash"`
		Data *document `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Data != nil && (wrapped.Data.Kind != "" || wrapped.Data.Title != "" || len(wrapped.Data.Items) > 0) {
		doc := *wrapped.Data
		if strings.TrimSpace(doc.Hash) == "" {
			doc.Hash = strings.TrimSpace(wrapped.Hash)
		}
		return doc, nil
	}
	var direct document
	if err := json.Unmarshal(raw, &direct); err != nil {
		return document{}, err
	}
	return direct, nil
}

type existingCatalogEntry struct {
	fileName string
	fullPath string
	doc      document
}

func loadCatalogState(catalogRoot string) (byHash map[string]string, byFolder map[string][]existingCatalogEntry) {
	byHash = make(map[string]string)
	byFolder = make(map[string][]existingCatalogEntry)
	subdirs, err := os.ReadDir(catalogRoot)
	if err != nil {
		return byHash, byFolder
	}
	for _, sub := range subdirs {
		if !sub.IsDir() {
			continue
		}
		folderPath := filepath.Join(catalogRoot, sub.Name())
		files, err := os.ReadDir(folderPath)
		if err != nil {
			continue
		}
		sort.Slice(files, func(i, j int) bool { return strings.ToLower(files[i].Name()) < strings.ToLower(files[j].Name()) })
		for _, f := range files {
			if f.IsDir() || !strings.EqualFold(filepath.Ext(f.Name()), ".json") {
				continue
			}
			full := filepath.Join(folderPath, f.Name())
			raw, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			doc, err := parseFlexibleDocJSON(raw)
			if err != nil {
				continue
			}
			if doc.Number == "" {
				stem := strings.TrimSuffix(f.Name(), filepath.Ext(f.Name()))
				if !strings.HasPrefix(strings.ToLower(stem), "без_номера_") {
					doc.Number = cleanNumber(text(stem))
				}
			}
			if doc.Hash != "" {
				byHash[doc.Hash] = full
			} else {
				byHash[fmt.Sprintf("%x", sha256.Sum256(raw))] = full
			}
			byFolder[sub.Name()] = append(byFolder[sub.Name()], existingCatalogEntry{
				fileName: f.Name(),
				fullPath: full,
				doc:      doc,
			})
		}
	}
	return byHash, byFolder
}

// checkPathAvailable returns (true, nil) when path does not exist, (false, nil) when it exists,
// and (false, err) for any os.Stat error other than os.ErrNotExist.
func checkPathAvailable(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, err
}

// writeDocumentExclusive creates path atomically with O_CREATE|O_EXCL so concurrent runners never overwrite it.
// Returns (true, nil) if written, (false, nil) if path already exists, or (false, err) on I/O failure.
func writeDocumentExclusive(path string, doc document) (bool, error) {
	available, err := checkPathAvailable(path)
	if err != nil {
		return false, err
	}
	if !available {
		return false, nil
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	_, writeErr := f.Write(append(encoded, '\n'))
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(path)
		return false, writeErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	return true, nil
}

type exportOutcome struct {
	Path            string `json:"path"`
	Folder          string `json:"folder"`
	TargetDocument  string `json:"target_document"`
	Number          string `json:"number"`
	Duplicate       bool   `json:"duplicate"`
	SuspiciousDate  bool   `json:"suspicious_date"`
	SkippedSameHash bool   `json:"skipped_same_hash"`
}

// exportDocumentToCatalog writes a recognized document into <catalogRoot>/<DocumentFolder>/<Number>.json
// preserving leading zeros, flagging duplicates without overwriting existing files (even under concurrency),
// and marking suspicious dates.
func exportDocumentToCatalog(catalogRoot string, doc document) (exportOutcome, error) {
	if err := os.MkdirAll(catalogRoot, 0755); err != nil {
		return exportOutcome{}, err
	}
	doc.Number = cleanNumber(doc.Number)
	rawDate := doc.Date
	doc.normalize(doc.Kind, doc.Rotation)
	if doc.Date == "" && rawDate != "" && doc.DateCandidate == "" {
		doc.DateCandidate = rawDate
	}
	if doc.TargetDocument == "" {
		doc.TargetDocument = kindTargetDoc(doc.Kind, doc.Title)
	}
	folderName := kindFolderName(doc.Kind, doc.TargetDocument)
	targetDir := filepath.Join(catalogRoot, folderName)
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return exportOutcome{}, err
	}

	byHash, byFolder := loadCatalogState(catalogRoot)
	if doc.Hash != "" {
		if existingPath, ok := byHash[doc.Hash]; ok {
			return exportOutcome{
				Path:            existingPath,
				Folder:          filepath.Base(filepath.Dir(existingPath)),
				TargetDocument:  doc.TargetDocument,
				Number:          string(doc.Number),
				Duplicate:       doc.Duplicate,
				SuspiciousDate:  doc.SuspiciousDate,
				SkippedSameHash: true,
			}, nil
		}
	}

	entries := byFolder[folderName]
	numKey := canonicalNumberKey(doc.Number)
	if numKey != "" {
		for _, prev := range entries {
			prevKey := canonicalNumberKey(prev.doc.Number)
			if prevKey != "" && prevKey == numKey {
				doc.Duplicate = true
				doc.DuplicateOf = prev.fileName
				doc.addReview(text("Возможный дубль номера в папке (совпадает с " + prev.fileName + ")"))
				break
			}
		}
	}

	stem := sanitizeNumberFileStem(doc.Number)
	var outPath string
	if stem == "" {
		doc.addReview("Номер документа не распознан — проверьте по оригиналу")
		for idx := 1; idx <= 100000; idx++ {
			candidate := filepath.Join(targetDir, fmt.Sprintf("без_номера_%03d.json", idx))
			written, err := writeDocumentExclusive(candidate, doc)
			if err != nil {
				return exportOutcome{}, err
			}
			if written {
				outPath = candidate
				break
			}
		}
	} else {
		primaryName := stem + ".json"
		if !doc.Duplicate {
			primaryPath := filepath.Join(targetDir, primaryName)
			written, err := writeDocumentExclusive(primaryPath, doc)
			if err != nil {
				return exportOutcome{}, err
			}
			if written {
				outPath = primaryPath
			} else {
				// Another process or prior file already owns primaryName
				doc.Duplicate = true
				doc.DuplicateOf = primaryName
				doc.addReview(text("Возможный дубль номера в папке (совпадает с " + primaryName + ")"))
			}
		}
		if outPath == "" {
			for idx := 2; idx <= 100000; idx++ {
				dupPath := filepath.Join(targetDir, fmt.Sprintf("%s__дубль%d.json", stem, idx))
				written, err := writeDocumentExclusive(dupPath, doc)
				if err != nil {
					return exportOutcome{}, err
				}
				if written {
					outPath = dupPath
					break
				}
			}
		}
	}
	if outPath == "" {
		return exportOutcome{}, errors.New("исчерпан лимит свободных имён файлов в папке")
	}

	return exportOutcome{
		Path:           outPath,
		Folder:         folderName,
		TargetDocument: doc.TargetDocument,
		Number:         string(doc.Number),
		Duplicate:      doc.Duplicate,
		SuspiciousDate: doc.SuspiciousDate,
	}, nil
}

func supportedImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".bmp", ".tif", ".tiff", ".webp":
		return true
	}
	return false
}

func scanPhotosToCatalog(ctx context.Context, photosDir, catalogRoot, kind string, ocr *recognizer) ([]exportOutcome, error) {
	entries, err := os.ReadDir(photosDir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name()) })
	var outcomes []exportOutcome
	var failures int
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !supportedImageExt(entry.Name()) {
			continue
		}
		photoPath := filepath.Join(photosDir, entry.Name())
		raw, err := os.ReadFile(photoPath)
		if err != nil {
			failures++
			fmt.Fprintln(os.Stderr, entry.Name(), err)
			continue
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(raw))
		byHash, _ := loadCatalogState(catalogRoot)
		if existing, ok := byHash[hash]; ok {
			outcomes = append(outcomes, exportOutcome{
				Path:            existing,
				Folder:          filepath.Base(filepath.Dir(existing)),
				SkippedSameHash: true,
			})
			continue
		}
		doc, err := ocr.recognize(ctx, raw, kind, nil)
		if err != nil {
			failures++
			fmt.Fprintln(os.Stderr, entry.Name(), err)
			continue
		}
		doc.Hash = hash
		if absPhoto, aErr := filepath.Abs(photoPath); aErr == nil {
			doc.SourcePhoto = absPhoto
		} else {
			doc.SourcePhoto = photoPath
		}
		outcome, err := exportDocumentToCatalog(catalogRoot, doc)
		if err != nil {
			failures++
			fmt.Fprintln(os.Stderr, entry.Name(), err)
			continue
		}
		outcomes = append(outcomes, outcome)
		fmt.Printf("%s -> %s (№ %s, дубль=%t, сомнит.дата=%t)\n",
			entry.Name(), outcome.Path, outcome.Number, outcome.Duplicate, outcome.SuspiciousDate)
	}
	if failures > 0 {
		return outcomes, fmt.Errorf("ошибок при обработке снимков: %d", failures)
	}
	return outcomes, nil
}

func importJSONFolderToCatalog(jsonDir, catalogRoot string) ([]exportOutcome, error) {
	entries, err := os.ReadDir(jsonDir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name()) })
	var outcomes []exportOutcome
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			continue
		}
		full := filepath.Join(jsonDir, entry.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			return outcomes, err
		}
		doc, err := parseFlexibleDocJSON(raw)
		if err != nil {
			return outcomes, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		if strings.TrimSpace(doc.Hash) == "" {
			doc.Hash = fmt.Sprintf("%x", sha256.Sum256(raw))
		}
		if doc.Kind == "" {
			doc.Kind = classify(doc.Title, "unknown")
		}
		outcome, err := exportDocumentToCatalog(catalogRoot, doc)
		if err != nil {
			return outcomes, err
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}
