package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestCleanNumberLeadingZerosAndSuffixes(t *testing.T) {
	cases := map[text]text{
		"001":         "001",
		"0007":        "0007",
		"№ 0015":      "0015",
		"Акт № 321 а": "321а",
		"Акт № 007 б": "007б",
		"N 144":       "144",
		"№ 013/2":     "013/2",
	}
	for in, want := range cases {
		if got := cleanNumber(in); got != want {
			t.Fatalf("cleanNumber(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCatalogExportFoldersLeadingZerosDuplicatesAndSuspiciousDates(t *testing.T) {
	root := t.TempDir()

	// 1. Document with leading zeros in number ("001") and inventory ("000000101"), unambiguous date ("2025-09-25")
	doc1 := document{
		Kind:   "asset_acceptance",
		Title:  "Акт о принятии к учёту ОС",
		Number: "№ 001",
		Date:   "25.09.2025",
		Hash:   "hash-001",
		Items: []item{
			{Name: "Пример А", Inventory: "000000101", Quantity: "1", Amount: "100.00"},
		},
	}
	out1, err := exportDocumentToCatalog(root, doc1)
	if err != nil {
		t.Fatalf("export doc1 failed: %v", err)
	}
	if out1.Folder != "Принятие к учету объектов ОС" || out1.TargetDocument != "ПринятиеКУчетуОС" {
		t.Fatalf("unexpected folder/target for doc1: %+v", out1)
	}
	if filepath.Base(out1.Path) != "001.json" {
		t.Fatalf("leading zeros not preserved in filename: %s", out1.Path)
	}
	if out1.SuspiciousDate || out1.Duplicate {
		t.Fatalf("doc1 should not be suspicious or duplicate: %+v", out1)
	}
	raw1, err := os.ReadFile(out1.Path)
	if err != nil {
		t.Fatal(err)
	}
	var saved1 document
	if err := json.Unmarshal(raw1, &saved1); err != nil {
		t.Fatal(err)
	}
	if saved1.Number != "001" || saved1.Items[0].Inventory != "000000101" {
		t.Fatalf("leading zeros lost in JSON content: %+v", saved1)
	}

	// 2. Exact same SHA-256 hash -> skipped without creating duplicate file
	outSameHash, err := exportDocumentToCatalog(root, doc1)
	if err != nil {
		t.Fatal(err)
	}
	if !outSameHash.SkippedSameHash || outSameHash.Path != out1.Path {
		t.Fatalf("expected same hash to be skipped: %+v", outSameHash)
	}

	// 3. Another photo with number "1" (canonical collision with "001") and ambiguous day/month date "06.08.2025"
	docDup := document{
		Kind:   "asset_acceptance",
		Title:  "Акт о принятии к учёту ОС",
		Number: "1",
		Date:   "06.08.2025",
		Hash:   "hash-002",
		Items:  []item{{Name: "Пример Б", Inventory: "000000102", Quantity: "1", Amount: "200.00"}},
	}
	outDup, err := exportDocumentToCatalog(root, docDup)
	if err != nil {
		t.Fatalf("export docDup failed: %v", err)
	}
	if !outDup.Duplicate || !outDup.SuspiciousDate {
		t.Fatalf("expected duplicate=true and suspicious_date=true, got: %+v", outDup)
	}
	if !strings.Contains(filepath.Base(outDup.Path), "__дубль") {
		t.Fatalf("expected non-clobbering duplicate filename, got: %s", outDup.Path)
	}
	if _, err := os.Stat(out1.Path); err != nil {
		t.Fatalf("original 001.json was clobbered: %v", err)
	}

	// 4. Verify mapping for all 8 confirmed 1C Documents
	routing := []struct {
		kind      string
		title     text
		wantDoc1C string
		wantDir   string
	}{
		{"asset_acceptance", "Акт о принятии к учёту", "ПринятиеКУчетуОС", "Принятие к учету объектов ОС"},
		{"asset_receipt", "Поступление ОС", "ПоступлениеОС", "Поступление ОС"},
		{"materials_receipt", "Поступление МЗ", "ПоступлениеМЗ", "Поступление МЗ"},
		{"asset_writeoff", "Акт о списании ОС-4", "СписаниеОбъектовОС", "Списание объектов ОС"},
		{"asset_transfer", "Накладная ОС-2", "НакладнаяНаВнутреннееПеремещениеОС2", "Накладная на внутреннее перемещение ОС-2"},
		{"invoice", "Расходная накладная", "Накладная", "Накладная"},
		{"requisition", "Накладная (требование)", "НакладнаяТребование", "Накладная-требование"},
		{"requisition", "Требование-накладная ОКУД 0315006", "ТребованиеНакладная0315006", "Требование-накладная 0315006"},
	}
	for i, tc := range routing {
		d := document{Kind: tc.kind, Title: tc.title, Number: text([]byte{'1', byte('0' + i)}), Date: "2025-10-20"}
		res, err := exportDocumentToCatalog(root, d)
		if err != nil {
			t.Fatal(err)
		}
		if res.TargetDocument != tc.wantDoc1C || res.Folder != tc.wantDir {
			t.Fatalf("routing[%d] got (%s, %s), want (%s, %s)", i, res.TargetDocument, res.Folder, tc.wantDoc1C, tc.wantDir)
		}
	}
}

func TestImportJSONWithoutHashComputesRawSHA256AndSkipsRepeat(t *testing.T) {
	srcDir := t.TempDir()
	catalogDir := t.TempDir()

	// JSON without "hash" field (with Windows UTF-8 BOM) and with leading zeros number "0007"
	noHashJSON := "\xef\xbb\xbf" + `{"kind":"asset_acceptance","title":"Акт принятия ОС","number":"0007","date":"2025-10-20","items":[{"name":"Сервер","inventory_number":"00012345","quantity":"1","amount":"50000"}]}`
	srcFile := filepath.Join(srcDir, "input_0007.json")
	if err := os.WriteFile(srcFile, []byte(noHashJSON), 0600); err != nil {
		t.Fatal(err)
	}

	// First import -> creates 0007.json with computed SHA-256 hash
	first, err := importJSONFolderToCatalog(srcDir, catalogDir)
	if err != nil || len(first) != 1 {
		t.Fatalf("first import failed: %+v, err=%v", first, err)
	}
	if filepath.Base(first[0].Path) != "0007.json" || first[0].SkippedSameHash || first[0].Duplicate {
		t.Fatalf("unexpected first import outcome: %+v", first[0])
	}

	// Second import of exact same JSON without "hash" -> must skip via raw SHA-256 and NOT create 0007__дубль2.json
	second, err := importJSONFolderToCatalog(srcDir, catalogDir)
	if err != nil || len(second) != 1 {
		t.Fatalf("second import failed: %+v, err=%v", second, err)
	}
	if !second[0].SkippedSameHash || second[0].Path != first[0].Path {
		t.Fatalf("expected second import to skip identical raw JSON without hash, got: %+v", second[0])
	}
	folderFiles, err := os.ReadDir(filepath.Dir(first[0].Path))
	if err != nil {
		t.Fatal(err)
	}
	if len(folderFiles) != 1 {
		t.Fatalf("expected exactly 1 file (0007.json), found %d files", len(folderFiles))
	}

	// Third import: a DIFFERENT JSON (different content, still no "hash") with the same number "0007" -> must create 0007__дубль2.json
	srcDir2 := t.TempDir()
	diffJSON := `{"kind":"asset_acceptance","title":"Акт принятия ОС (другой скан)","number":"0007","date":"2025-10-21","items":[{"name":"Коммутатор","inventory_number":"00099999","quantity":"1","amount":"15000"}]}`
	if err := os.WriteFile(filepath.Join(srcDir2, "other_0007.json"), []byte(diffJSON), 0600); err != nil {
		t.Fatal(err)
	}
	third, err := importJSONFolderToCatalog(srcDir2, catalogDir)
	if err != nil || len(third) != 1 {
		t.Fatalf("third import failed: %+v, err=%v", third, err)
	}
	if !third[0].Duplicate || filepath.Base(third[0].Path) != "0007__дубль2.json" {
		t.Fatalf("expected 0007__дубль2.json for distinct JSON with same number, got: %+v", third[0])
	}
}

func TestFilenameLengthCapStatErrorsAndConcurrentExclusivity(t *testing.T) {
	// 1. Filename stem length cap & reserved Windows names
	longNumber := text("0007-" + strings.Repeat("АБВГДЕ1234", 25))
	stem := sanitizeNumberFileStem(longNumber)
	if len([]rune(stem)) > maxNumberStemRunes {
		t.Fatalf("stem length %d exceeds maxNumberStemRunes %d", len([]rune(stem)), maxNumberStemRunes)
	}
	if got := sanitizeNumberFileStem("CON"); got != "_CON" {
		t.Fatalf("expected Windows reserved name CON to be escaped, got %q", got)
	}

	root := t.TempDir()
	longOut, err := exportDocumentToCatalog(root, document{
		Kind: "invoice", Title: "Расходная накладная", Number: longNumber, Date: "2025-10-20", Hash: "long-hash",
	})
	if err != nil {
		t.Fatalf("export with long number failed: %v", err)
	}
	rawSaved, err := os.ReadFile(longOut.Path)
	if err != nil {
		t.Fatal(err)
	}
	var loadedLong document
	if err := json.Unmarshal(rawSaved, &loadedLong); err != nil {
		t.Fatal(err)
	}
	if loadedLong.Number != longNumber {
		t.Fatalf("full number inside JSON should be preserved, got len=%d", len(loadedLong.Number))
	}

	// 2. Stat errors other than os.ErrNotExist must be returned (e.g., NUL byte in path)
	if _, statErr := checkPathAvailable("bad\x00path.json"); statErr == nil {
		t.Fatal("expected checkPathAvailable to return non-NotExist Stat error on invalid path")
	}

	// 3. Concurrent execution exclusivity: 16 goroutines writing number "0007" with distinct hashes simultaneously
	raceDir := t.TempDir()
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	paths := make(chan string, workers)

	startGate := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			out, e := exportDocumentToCatalog(raceDir, document{
				Kind:   "asset_receipt",
				Title:  "Поступление ОС",
				Number: "0007",
				Date:   "2025-10-20",
				Hash:   fmt.Sprintf("concurrent-hash-%02d", idx),
				Notes:  text(fmt.Sprintf("worker-%02d", idx)),
			})
			if e != nil {
				errs <- e
				return
			}
			paths <- out.Path
		}(i)
	}
	close(startGate)
	wg.Wait()
	close(errs)
	close(paths)

	for e := range errs {
		t.Fatalf("concurrent export failed: %v", e)
	}
	uniquePaths := make(map[string]bool)
	uniqueNotes := make(map[string]bool)
	for p := range paths {
		if uniquePaths[p] {
			t.Fatalf("duplicate path returned across concurrent writers: %s", p)
		}
		uniquePaths[p] = true
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			t.Fatal(rErr)
		}
		var d document
		if jErr := json.Unmarshal(raw, &d); jErr != nil {
			t.Fatal(jErr)
		}
		uniqueNotes[string(d.Notes)] = true
	}
	if len(uniquePaths) != workers || len(uniqueNotes) != workers {
		t.Fatalf("concurrent overwrite occurred: paths=%d notes=%d, want %d", len(uniquePaths), len(uniqueNotes), workers)
	}
}

func TestONNXRuntimeOrientationSafety(t *testing.T) {
	r := &recognizer{
		dllPath:   filepath.Join("..", "runtime", "onnxruntime.dll"),
		modelPath: filepath.Join("..", "runtime", "orientation.onnx"),
	}
	defer r.close()
	sample := image.NewNRGBA(image.Rect(0, 0, 260, 340))
	for i := 0; i < 2; i++ {
		runtime.GC()
		angle, err := r.orientation(context.Background(), sample)
		if err != nil {
			t.Fatalf("ONNX orientation failed: %v", err)
		}
		if angle != 0 && angle != 90 && angle != 180 && angle != 270 {
			t.Fatalf("unexpected angle: %d", angle)
		}
	}
}
