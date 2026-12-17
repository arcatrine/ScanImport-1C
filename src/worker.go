package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var base = "https://huggingface.co/Qwen/Qwen3-VL-2B-Instruct-GGUF/resolve/52d6c8ffea26cc873ac5ad116f8631268d7eb503/"
var downloads = []struct{ path, url, sum string }{
	{"llama.zip", "https://github.com/ggml-org/llama.cpp/releases/download/b13045/llama-b13045-bin-win-vulkan-x64.zip", "23aa569bf57261b23feeb1f921d437e812c26136181fbecfe57ba709f5f8be31"},
	{"mmproj.gguf", base + "mmproj-Qwen3VL-2B-Instruct-Q8_0.gguf", "f9a68fabba69c3b81e153367b2c7521030b0fa8bb0de400c9599c8e6725f9c82"},
	{"Qwen.gguf", base + "Qwen3VL-2B-Instruct-Q4_K_M.gguf", "089d75c52f4b7ffc56ba998ffc50aae89fcafc755f9e7208aacca281dca6c2ae"},
}

func digest(p string) string {
	f, e := os.Open(p)
	if e != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func prepare() error {
	for _, d := range downloads {
		p := filepath.Join("runtime", d.path)
		fmt.Println("Проверка", d.path)
		if digest(p) == d.sum {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("не совпала контрольная сумма %s, проверьте файл", p)
		}
		fmt.Println("Загрузка", d.path)
		resp, e := (&http.Client{Timeout: 90 * time.Minute}).Get(d.url)
		if e != nil {
			return e
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return errors.New(resp.Status)
		}
		f, e := os.Create(p + ".part")
		if e != nil {
			resp.Body.Close()
			return e
		}
		_, e = io.Copy(f, resp.Body)
		f.Close()
		resp.Body.Close()
		if e != nil {
			return e
		}
		if digest(p+".part") != d.sum {
			return fmt.Errorf("ошибка проверки загрузки %s", d.path)
		}
		if e = os.Rename(p+".part", p); e != nil {
			return e
		}
	}
	z, e := zip.OpenReader("runtime/llama.zip")
	if e != nil {
		return e
	}
	defer z.Close()
	if e = os.MkdirAll("runtime/llama", 0755); e != nil {
		return e
	}
	for _, a := range z.File {
		if a.FileInfo().IsDir() || !filepath.IsLocal(a.Name) {
			continue
		}
		dst := filepath.Join("runtime/llama", filepath.Base(a.Name))
		r, e := a.Open()
		if e != nil {
			return e
		}
		data, e := io.ReadAll(r)
		r.Close()
		if e != nil {
			return e
		}
		if digest(dst) != fmt.Sprintf("%x", sha256.Sum256(data)) {
			if e = os.WriteFile(dst, data, 0644); e != nil {
				return e
			}
		}
	}
	return nil
}

var local = &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var backend, secret string

func token() string { var buf [24]byte; rand.Read(buf[:]); return hex.EncodeToString(buf[:]) }

func fetchJSON(ctx context.Context, method, path string, data, out any) error {
	var b bytes.Buffer
	if data != nil {
		if err := json.NewEncoder(&b).Encode(data); err != nil {
			return err
		}
	}
	r, e := http.NewRequestWithContext(ctx, method, backend+path, &b)
	if e != nil {
		return e
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+secret)
	resp, e := local.Do(r)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New(resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func engine(parent context.Context, cpu bool) (func(), error) {
	addr, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return nil, e
	}
	port := fmt.Sprint(addr.Addr().(*net.TCPAddr).Port)
	addr.Close()
	backend = "http://127.0.0.1:" + port
	secret = token()
	args := []string{"-m", "runtime/Qwen.gguf", "--mmproj", "runtime/mmproj.gguf", "--host", "127.0.0.1", "--port", port, "-c", "8192", "-np", "1", "--api-key", secret, "--no-webui", "--log-disable"}
	if cpu {
		args = append(args, "--device", "none", "-ngl", "0", "--no-mmproj-offload")
	} else {
		args = append(args, "-ngl", "99")
	}
	ctx, stop := context.WithCancel(parent)
	cmd := exec.CommandContext(ctx, "runtime/llama/llama-server.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Stderr = os.Stderr
	if e = cmd.Start(); e != nil {
		stop()
		return nil, e
	}
	job, _ := windows.CreateJobObject(nil, nil)
	if job != 0 {
		var cfg windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		cfg.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&cfg)), uint32(unsafe.Sizeof(cfg)))
		if h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid)); err == nil {
			windows.AssignProcessToJobObject(job, h)
			windows.CloseHandle(h)
		}
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	cleanup := func() {
		stop()
		if job != 0 {
			windows.CloseHandle(job)
		}
		<-done
	}
	for i := 0; i < 120; i++ {
		select {
		case <-done:
			cleanup()
			return nil, errors.New("движок завершил работу")
		case <-time.After(time.Second):
		}
		var v struct{ Status string }
		c, cancel := context.WithTimeout(ctx, time.Second)
		e = fetchJSON(c, "GET", "/health", nil, &v)
		cancel()
		if e == nil && v.Status == "ok" {
			return cleanup, nil
		}
	}
	cleanup()
	return nil, errors.New("модель не запустилась за отведённое время")
}

type result struct {
	State   string         `json:"state"`
	Error   string         `json:"error"`
	Hash    string         `json:"hash"`
	Data    document       `json:"data"`
	Preview []byte         `json:"preview"`
	Export  *exportOutcome `json:"export,omitempty"`
}

type queue struct {
	sync.Mutex
	jobs        map[string]*result
	busy        bool
	ocr         *recognizer
	catalogRoot string
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (q *queue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != "127.0.0.1:17862" || r.Header.Get("Origin") != "" || r.Header.Get("X-Photo1C") != "1" {
		http.Error(w, "Local 1C only", 403)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if r.Method == "GET" && path == "health" {
		reply(w, 200, map[string]string{"state": "ready", "catalog": q.catalogRoot})
		return
	}
	if r.Method == "GET" && strings.HasPrefix(path, "job/") {
		id := strings.TrimPrefix(path, "job/")
		q.Lock()
		res, exists := q.jobs[id]
		q.Unlock()
		if !exists {
			http.Error(w, "unknown job", 404)
		} else if res == nil {
			reply(w, 202, map[string]string{"state": "busy"})
		} else {
			reply(w, 200, res)
		}
		return
	}
	kind := strings.TrimPrefix(path, "read/")
	if r.Method != "POST" || kind == path || kindLabel(kind) == "" {
		http.Error(w, "unknown kind", 400)
		return
	}
	targetCatalog := strings.TrimSpace(r.Header.Get("X-Catalog-Dir"))
	if r.Header.Get("X-Path-Format") == "url" {
		decoded, err := url.PathUnescape(targetCatalog)
		if err != nil {
			http.Error(w, "catalog", 400)
			return
		}
		targetCatalog = decoded
	}
	if targetCatalog == "" {
		targetCatalog = q.catalogRoot
	}
	sourcePhoto := strings.TrimSpace(r.Header.Get("X-Source-Photo"))
	if r.Header.Get("X-Path-Format") == "url" {
		decoded, err := url.PathUnescape(sourcePhoto)
		if err != nil {
			http.Error(w, "photo", 400)
			return
		}
		sourcePhoto = decoded
	}

	q.Lock()
	if q.busy {
		q.Unlock()
		http.Error(w, "busy", 409)
		return
	}
	q.busy = true
	q.Unlock()
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	cfg, _, ec := image.DecodeConfig(bytes.NewReader(b))
	if e != nil || ec != nil || cfg.Width < 100 || cfg.Height < 100 || int64(cfg.Width)*int64(cfg.Height) > 48000000 || max(cfg.Width, cfg.Height) > min(cfg.Width, cfg.Height)*8 {
		q.Lock()
		q.busy = false
		q.Unlock()
		http.Error(w, "unsupported image", 422)
		return
	}
	id := token()
	q.Lock()
	q.jobs[id] = nil
	q.Unlock()
	go q.run(id, b, kind, targetCatalog, sourcePhoto)
	reply(w, 202, map[string]string{"id": id})
}

func (q *queue) run(id string, b []byte, kind, targetCatalog, sourcePhoto string) {
	out := &result{State: "error", Hash: fmt.Sprintf("%x", sha256.Sum256(b))}
	defer func() {
		if recover() != nil {
			out.Error = "Не удалось разобрать изображение"
		}
		q.Lock()
		q.jobs[id] = out
		q.busy = false
		q.Unlock()
		time.AfterFunc(10*time.Minute, func() { q.Lock(); delete(q.jobs, id); q.Unlock() })
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	doc, e := q.ocr.recognize(ctx, b, kind, nil)
	if e != nil {
		out.Error = e.Error()
		return
	}
	doc.Hash = out.Hash
	doc.SourcePhoto = sourcePhoto
	img, e := loadPhoto(b)
	if e != nil {
		out.Error = e.Error()
		return
	}
	var buf bytes.Buffer
	if e = jpeg.Encode(&buf, fit(rotate(img, doc.Rotation, false), 1900, 1900), &jpeg.Options{Quality: 92}); e != nil {
		out.Error = e.Error()
		return
	}
	if targetCatalog != "" {
		if exp, expErr := exportDocumentToCatalog(targetCatalog, doc); expErr == nil {
			out.Export = &exp
			if exp.Duplicate {
				doc.Duplicate = true
			}
		} else {
			doc.addReview(text("Не удалось сохранить JSON: " + expErr.Error()))
		}
	}
	out.Preview = buf.Bytes()
	out.Data = doc
	out.State = "ok"
}

func runApp() error {
	scanDir := flag.String("scan-dir", "", "папка с фотографиями для пакетного распознавания в каталог обмена")
	importJSON := flag.String("import-json", "", "папка с готовыми JSON для раскладки по папкам видов документов")
	catalogDir := flag.String("catalog", "", "корневой каталог обмена с подпапками документов 1С")
	kindFlag := flag.String("kind", "auto", "вид документа (auto или код вида)")
	cpuFlag := flag.Bool("cpu", false, "запустить локальную модель на процессоре")
	flag.Parse()

	if *importJSON != "" {
		if *catalogDir == "" {
			return errors.New("укажите -catalog <каталог_обмена> для раскладки JSON по папкам")
		}
		outcomes, err := importJSONFolderToCatalog(*importJSON, *catalogDir)
		if err != nil {
			return err
		}
		fmt.Printf("Разложено JSON-файлов по папкам: %d -> %s\n", len(outcomes), *catalogDir)
		return nil
	}

	exe, e := os.Executable()
	if e != nil {
		return e
	}
	absScanDir := ""
	if *scanDir != "" {
		absScanDir, e = filepath.Abs(*scanDir)
		if e != nil {
			return e
		}
	}
	absCatalog := ""
	if *catalogDir != "" {
		absCatalog, e = filepath.Abs(*catalogDir)
		if e != nil {
			return e
		}
	}
	if e = os.Chdir(filepath.Dir(exe)); e != nil {
		return e
	}

	cpu := *cpuFlag || (flag.NArg() > 0 && flag.Arg(0) == "cpu")
	if absScanDir != "" {
		if absCatalog == "" {
			absCatalog = filepath.Join(filepath.Dir(exe), "catalog")
		}
		if e = prepare(); e != nil {
			return e
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		r := &recognizer{modelPath: "runtime/orientation.onnx", dllPath: "runtime/onnxruntime.dll"}
		defer r.close()
		closeModel, e := engine(ctx, cpu)
		if e != nil && !cpu {
			fmt.Println("Пробую процессор")
			closeModel, e = engine(ctx, true)
		}
		if e != nil {
			return e
		}
		defer closeModel()
		_, err := scanPhotosToCatalog(ctx, absScanDir, absCatalog, *kindFlag, r)
		return err
	}

	l, e := net.Listen("tcp4", "127.0.0.1:17862")
	if e != nil {
		return e
	}
	defer l.Close()
	fmt.Println("Фото → 1С   |   Локальное распознавание\nПри первом запуске загружаются веса Qwen3-VL и llama.cpp (1,6 ГБ).")
	if e = prepare(); e != nil {
		return e
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	r := &recognizer{modelPath: "runtime/orientation.onnx", dllPath: "runtime/onnxruntime.dll"}
	defer r.close()
	_ = r.start()
	closeModel, e := engine(ctx, cpu)
	if e != nil && !cpu {
		fmt.Println("Пробую процессор")
		closeModel, e = engine(ctx, true)
	}
	if e != nil {
		return e
	}
	defer closeModel()
	fmt.Println("Готово. Откройте ЗагрузкаСкана.epf в 1С.\nОставьте это окно открытым. Для выхода нажмите Ctrl+C.")
	srv := http.Server{
		Handler:      &queue{jobs: make(map[string]*result), ocr: r, catalogRoot: absCatalog},
		ReadTimeout:  60 * time.Second,
		WriteTimeout: 90 * time.Second,
		IdleTimeout:  90 * time.Second,
	}
	go func() { <-ctx.Done(); srv.Close() }()
	return srv.Serve(l)
}

func main() {
	windows.SetConsoleOutputCP(65001)
	if err := runApp(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
