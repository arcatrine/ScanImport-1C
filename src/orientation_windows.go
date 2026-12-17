package main

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Slots in the OrtApi table from Microsoft's onnxruntime_c_api.h v1.24.4.
const (
	ortGetErrorCode          = 1
	ortCreateEnv             = 3
	ortCreateSession         = 7
	ortRun                   = 9
	ortCreateSessionOptions  = 10
	ortSetIntraOpNumThreads  = 24
	ortCreateTensorWithData  = 49
	ortCreateCPUMemoryInfo   = 69
	ortReleaseEnv            = 92
	ortReleaseStatus         = 93
	ortReleaseMemoryInfo     = 94
	ortReleaseSession        = 95
	ortReleaseValue          = 96
	ortReleaseSessionOptions = 100
)

type orientationSession struct {
	dll     *windows.DLL
	api     [ortReleaseSessionOptions + 1]uintptr
	env     uintptr
	session uintptr
	memory  uintptr
}

func openOrientation(dll, model string) (_ *orientationSession, err error) {
	library, err := windows.LoadDLL(dll)
	if err != nil {
		return nil, err
	}
	o := &orientationSession{dll: library}
	defer func() {
		if err != nil {
			o.close()
		}
	}()
	proc, err := library.FindProc("OrtGetApiBase")
	if err != nil {
		return nil, err
	}
	base, _, _ := proc.Call()
	var getAPI uintptr
	if err := readNative(base, unsafe.Pointer(&getAPI), unsafe.Sizeof(getAPI)); err != nil || getAPI == 0 {
		return nil, fmt.Errorf("в DLL отсутствует таблица ONNX Runtime")
	}
	table, _, _ := syscall.SyscallN(getAPI, 24)
	if err := readNative(table, unsafe.Pointer(&o.api[0]), unsafe.Sizeof(o.api)); err != nil {
		return nil, fmt.Errorf("не удалось прочитать API ONNX Runtime 24: %w", err)
	}

	var pins runtime.Pinner
	defer pins.Unpin()

	nameBytes := []byte("Photo1C\x00")
	pins.Pin(&nameBytes[0])
	pins.Pin(&o.env)
	status, _, _ := syscall.SyscallN(o.api[ortCreateEnv], 3, uintptr(unsafe.Pointer(&nameBytes[0])), uintptr(unsafe.Pointer(&o.env)))
	if err := o.check("создание среды", status); err != nil {
		return nil, err
	}
	var options uintptr
	pins.Pin(&options)
	status, _, _ = syscall.SyscallN(o.api[ortCreateSessionOptions], uintptr(unsafe.Pointer(&options)))
	if err := o.check("настройка сеанса", status); err != nil {
		return nil, err
	}
	defer o.release(ortReleaseSessionOptions, options)
	status, _, _ = syscall.SyscallN(o.api[ortSetIntraOpNumThreads], options, 2)
	if err := o.check("число потоков", status); err != nil {
		return nil, err
	}
	pathUTF16, err := windows.UTF16FromString(model)
	if err != nil {
		return nil, err
	}
	pins.Pin(&pathUTF16[0])
	pins.Pin(&o.session)
	status, _, _ = syscall.SyscallN(o.api[ortCreateSession], o.env, uintptr(unsafe.Pointer(&pathUTF16[0])), options, uintptr(unsafe.Pointer(&o.session)))
	if err := o.check("загрузка модели поворота", status); err != nil {
		return nil, err
	}
	pins.Pin(&o.memory)
	status, _, _ = syscall.SyscallN(o.api[ortCreateCPUMemoryInfo], 0, 0, uintptr(unsafe.Pointer(&o.memory)))
	if err := o.check("выделение памяти", status); err != nil {
		return nil, err
	}
	return o, nil
}

func readNative(address uintptr, dst unsafe.Pointer, size uintptr) error {
	if address == 0 {
		return fmt.Errorf("нулевой адрес API")
	}
	var read uintptr
	if err := windows.ReadProcessMemory(windows.CurrentProcess(), address, (*byte)(dst), size, &read); err != nil {
		return err
	}
	if read != size {
		return fmt.Errorf("получено %d байт из %d", read, size)
	}
	return nil
}

func (o *orientationSession) release(slot int, value uintptr) {
	if value != 0 {
		syscall.SyscallN(o.api[slot], value)
	}
}

func (o *orientationSession) check(stage string, status uintptr) error {
	if status == 0 {
		return nil
	}
	code, _, _ := syscall.SyscallN(o.api[ortGetErrorCode], status)
	o.release(ortReleaseStatus, status)
	return fmt.Errorf("ONNX Runtime — %s, код %d", stage, code)
}

func (o *orientationSession) close() {
	o.release(ortReleaseMemoryInfo, o.memory)
	o.release(ortReleaseSession, o.session)
	o.release(ortReleaseEnv, o.env)
	o.memory, o.session, o.env = 0, 0, 0
	if o.dll != nil {
		_ = o.dll.Release()
		o.dll = nil
	}
}

func (o *orientationSession) tensor(pins *runtime.Pinner, data []float32, shape []int64) (uintptr, error) {
	if len(data) == 0 || len(shape) == 0 {
		return 0, fmt.Errorf("пустой тензор")
	}
	var value uintptr
	pins.Pin(&data[0])
	pins.Pin(&shape[0])
	pins.Pin(&value)
	status, _, _ := syscall.SyscallN(o.api[ortCreateTensorWithData], o.memory,
		uintptr(unsafe.Pointer(&data[0])), uintptr(4*len(data)), uintptr(unsafe.Pointer(&shape[0])),
		uintptr(len(shape)), 1, uintptr(unsafe.Pointer(&value)))
	return value, o.check("создание тензора", status)
}

func (o *orientationSession) run(values []float32) ([4]float32, error) {
	var scores [4]float32
	if len(values) != 3*224*224 {
		return scores, fmt.Errorf("некорректный размер входного буфера: %d", len(values))
	}
	inputShape := []int64{1, 3, 224, 224}
	outputShape := []int64{1, 4}
	inputNameBytes := []byte("x\x00")
	outputNameBytes := []byte("fetch_name_0\x00")
	inputName := &inputNameBytes[0]
	outputName := &outputNameBytes[0]
	var input, output, result uintptr

	var pins runtime.Pinner
	defer pins.Unpin()

	input, err := o.tensor(&pins, values, inputShape)
	if err != nil {
		return scores, err
	}
	defer o.release(ortReleaseValue, input)
	output, err = o.tensor(&pins, scores[:], outputShape)
	if err != nil {
		return scores, err
	}
	defer o.release(ortReleaseValue, output)

	result = output
	pins.Pin(&inputNameBytes[0])
	pins.Pin(&outputNameBytes[0])
	pins.Pin(&inputName)
	pins.Pin(&outputName)
	pins.Pin(&input)
	pins.Pin(&result)

	status, _, _ := syscall.SyscallN(o.api[ortRun], o.session, 0,
		uintptr(unsafe.Pointer(&inputName)), uintptr(unsafe.Pointer(&input)), 1,
		uintptr(unsafe.Pointer(&outputName)), 1, uintptr(unsafe.Pointer(&result)))
	if result != output {
		o.release(ortReleaseValue, result)
		return scores, fmt.Errorf("неожиданный выходной тензор")
	}
	return scores, o.check("запуск модели поворота", status)
}
