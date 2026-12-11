//go:build desktop && windows

package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	webview2MinVersion = "86.0.616.0"
	webview2ClientKey  = `Software\Microsoft\EdgeUpdate\ClientState\`
)

var webview2ChannelGUIDs = [4]string{
	"{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}",
	"{2CD8A007-E189-409D-A2C8-9AF4EF3C72AA}",
	"{0D50BFEC-CD6A-4F9A-964C-C7416E3ACB10}",
	"{65C35B14-6C1D-4122-AC46-7148CC9D6497}",
}

var (
	ole32DLL                      = windows.NewLazySystemDLL("ole32.dll")
	dcompDLL                      = windows.NewLazySystemDLL("dcomp.dll")
	shell32ComDLL                 = windows.NewLazySystemDLL("shell32.dll")
	procOleInitialize             = ole32DLL.NewProc("OleInitialize")
	procOleUninitialize           = ole32DLL.NewProc("OleUninitialize")
	procRegisterDragDrop          = ole32DLL.NewProc("RegisterDragDrop")
	procRevokeDragDrop            = ole32DLL.NewProc("RevokeDragDrop")
	procCoCreateInstance          = ole32DLL.NewProc("CoCreateInstance")
	procCoTaskMemAlloc            = ole32DLL.NewProc("CoTaskMemAlloc")
	procDCompositionCreateDevice2 = dcompDLL.NewProc("DCompositionCreateDevice2")
	procSHCreateItemFromPath      = shell32ComDLL.NewProc("SHCreateItemFromParsingName")
)

var (
	iidIUnknown           = mustGUID("{00000000-0000-0000-C000-000000000046}")
	iidDropTarget         = mustGUID("{00000122-0000-0000-C000-000000000046}")
	iidEnvOptions         = mustGUID("{2fde08a8-1e9a-4766-8c05-95a9ceb9d1c5}")
	iidEnvOptions2        = mustGUID("{ff85c98a-1ba7-4a6b-90c8-2b752c89e9e2}")
	iidEnvironment        = mustGUID("{b96d755e-0319-4e92-a296-23436f46a1fc}")
	iidEnvironment3       = mustGUID("{80a22ae3-be7c-4ce2-afe1-5a50056cdeeb}")
	iidCompController3    = mustGUID("{9570570e-4d76-4361-9ee1-f04d0dbdfb1e}")
	iidController         = mustGUID("{4D00C0D1-9434-4EB6-8078-8697A560334F}")
	iidController2        = mustGUID("{c979903e-d4ca-4228-92eb-47ee3fa96eab}")
	iidDCompositionDevice = mustGUID("{C37EA93A-E7AA-450D-B16F-9746CB0407F3}")
	clsidFileOpenDialog   = mustGUID("{DC1C5A9C-E88A-4dde-A5A1-60F82A20AEF7}")
	iidFileOpenDialog     = mustGUID("{d57c7288-d4ad-4768-be02-9d969532d960}")
	iidShellItem          = mustGUID("{43826d1e-e718-42ee-bc55-a1e261c37bfe}")
)

func mustGUID(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

func oleInitialize() bool {
	hr, _, _ := procOleInitialize.Call(0)
	return int32(hr) >= 0
}

func oleUninitialize() {
	_, _, _ = procOleUninitialize.Call()
}

// findWebView2DLL 在系统与当前用户注册表中定位兼容的 EmbeddedBrowserWebView.dll
func findWebView2DLL() (string, error) {
	arch := "x64"
	switch runtime.GOARCH {
	case "arm64":
		arch = "arm64"
	case "386":
		arch = "x86"
	}
	for _, guid := range webview2ChannelGUIDs {
		subKey := webview2ClientKey + guid
		for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
			key, err := registry.OpenKey(root, subKey, registry.READ|registry.WOW64_32KEY)
			if err != nil {
				continue
			}
			folder, _, err := key.GetStringValue("EBWebView")
			key.Close()
			if err != nil || folder == "" {
				continue
			}
			if compareDottedVersion(filepath.Base(folder), webview2MinVersion) < 0 {
				continue
			}
			dllPath := filepath.Join(folder, "EBWebView", arch, "EmbeddedBrowserWebView.dll")
			if _, err := os.Stat(dllPath); err == nil {
				return dllPath, nil
			}
		}
	}
	return "", errors.New("WebView2 runtime not found")
}

func webview2Available() bool {
	_, err := findWebView2DLL()
	return err == nil
}

func compareDottedVersion(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	if len(pa) < 4 || len(pb) < 4 {
		return -1
	}
	for i := range 4 {
		va, errA := strconv.Atoi(pa[i])
		vb, errB := strconv.Atoi(pb[i])
		if errA != nil || errB != nil {
			return -1
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func preventWebView2Overrides() {
	os.Setenv("WEBVIEW2_PIPE_FOR_SCRIPT_DEBUGGER", "")
	os.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", "")
	os.Setenv("WEBVIEW2_RELEASE_CHANNEL_PREFERENCE", "0")
	os.Setenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER", "")
	os.Setenv("WEBVIEW2_USER_DATA_FOLDER", "")
}

// ptrFromRaw 将系统或 COM 返回的原生堆地址转为 Go 强类型指针，仅用于非 Go 堆内存
func ptrFromRaw[T any](addr uintptr) *T {
	return *(**T)(unsafe.Pointer(&addr))
}

func allocCoTaskString(value string) *uint16 {
	units := utf16.Encode([]rune(value + "\x00"))
	addr, _, _ := procCoTaskMemAlloc.Call(uintptr(len(units) * 2))
	if addr == 0 {
		return nil
	}
	ptr := ptrFromRaw[uint16](addr)
	copy(unsafe.Slice(ptr, len(units)), units)
	return ptr
}

// comHeader 为不含 Go 指针的 COM 对象头，经 runtime.Pinner 固定地址供 COM 调用
type comHeader struct {
	vtbl uintptr
	id   uintptr
	refs int32
}

type comEntry struct {
	pin       runtime.Pinner
	primary   *comHeader
	secondary *comHeader
	iid1      *windows.GUID
	iid2      *windows.GUID
	strictQI  bool
	value     any
}

var (
	comNextID   atomic.Uintptr
	comRegistry sync.Map
)

func newCOMObject(vtbl uintptr, value any) *comHeader {
	id := comNextID.Add(1)
	header := &comHeader{vtbl: vtbl, id: id, refs: 1}
	entry := &comEntry{primary: header, value: value}
	entry.pin.Pin(header)
	comRegistry.Store(id, entry)
	return header
}

func newStrictCOMObject(vtbl uintptr, iid *windows.GUID, value any) *comHeader {
	id := comNextID.Add(1)
	header := &comHeader{vtbl: vtbl, id: id, refs: 1}
	entry := &comEntry{primary: header, iid1: iid, strictQI: true, value: value}
	entry.pin.Pin(header)
	comRegistry.Store(id, entry)
	return header
}

func newDualCOMObject(vtbl1, vtbl2 uintptr, iid1, iid2 *windows.GUID, value any) *comHeader {
	id := comNextID.Add(1)
	primary := &comHeader{vtbl: vtbl1, id: id, refs: 1}
	secondary := &comHeader{vtbl: vtbl2, id: id, refs: 1}
	entry := &comEntry{
		primary:   primary,
		secondary: secondary,
		iid1:      iid1,
		iid2:      iid2,
		strictQI:  true,
		value:     value,
	}
	entry.pin.Pin(primary)
	entry.pin.Pin(secondary)
	comRegistry.Store(id, entry)
	return primary
}

func lookupCOMEntry(header *comHeader) *comEntry {
	if header == nil {
		return nil
	}
	raw, ok := comRegistry.Load(header.id)
	if !ok {
		return nil
	}
	return raw.(*comEntry)
}

func comAddRef(this *comHeader) uintptr {
	entry := lookupCOMEntry(this)
	if entry == nil {
		return 0
	}
	return uintptr(atomic.AddInt32(&entry.primary.refs, 1))
}

func comRelease(this *comHeader) uintptr {
	entry := lookupCOMEntry(this)
	if entry == nil {
		return 0
	}
	refs := atomic.AddInt32(&entry.primary.refs, -1)
	if refs <= 0 {
		comRegistry.Delete(entry.primary.id)
		entry.pin.Unpin()
		return 0
	}
	return uintptr(refs)
}

func comQueryInterface(this *comHeader, refiid *windows.GUID, ppv **comHeader) uintptr {
	const eNoInterface = 0x80004002
	entry := lookupCOMEntry(this)
	if entry == nil || ppv == nil {
		return eNoInterface
	}
	if !entry.strictQI {
		*ppv = this
		comAddRef(this)
		return 0
	}
	if refiid == nil {
		*ppv = nil
		return eNoInterface
	}
	want := *refiid
	switch {
	case want == iidIUnknown || (entry.iid1 != nil && want == *entry.iid1):
		*ppv = entry.primary
		comAddRef(entry.primary)
		return 0
	case entry.iid2 != nil && want == *entry.iid2 && entry.secondary != nil:
		*ppv = entry.secondary
		comAddRef(entry.secondary)
		return 0
	default:
		*ppv = nil
		return eNoInterface
	}
}

var (
	cbQueryInterface = windows.NewCallback(comQueryInterface)
	cbAddRef         = windows.NewCallback(comAddRef)
	cbRelease        = windows.NewCallback(comRelease)
)

// ICoreWebView2EnvironmentOptions / Options2

type webview2EnvOptions struct {
	args string
}

var (
	envOptionsVtbl = [11]uintptr{
		cbQueryInterface,
		cbAddRef,
		cbRelease,
		windows.NewCallback(func(this *comHeader, out **uint16) uintptr {
			entry := lookupCOMEntry(this)
			args := ""
			if entry != nil {
				args = entry.value.(*webview2EnvOptions).args
			}
			*out = allocCoTaskString(args)
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
		windows.NewCallback(func(_ *comHeader, out **uint16) uintptr {
			*out = allocCoTaskString("")
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
		windows.NewCallback(func(_ *comHeader, out **uint16) uintptr {
			*out = allocCoTaskString(webview2MinVersion)
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
		windows.NewCallback(func(_ *comHeader, out *int32) uintptr {
			*out = 0
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
	}
	envOptions2Vtbl = [5]uintptr{
		cbQueryInterface,
		cbAddRef,
		cbRelease,
		windows.NewCallback(func(_ *comHeader, out *int32) uintptr {
			*out = 0
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
	}
)

type invokeCallback func(arg1, arg2 uintptr)

var genericHandlerVtbl = [4]uintptr{
	cbQueryInterface,
	cbAddRef,
	cbRelease,
	windows.NewCallback(func(this *comHeader, arg1, arg2 uintptr) uintptr {
		entry := lookupCOMEntry(this)
		if entry != nil {
			if fn, ok := entry.value.(invokeCallback); ok && fn != nil {
				fn(arg1, arg2)
			}
		}
		return 0
	}),
}

func newInvokeHandler(fn invokeCallback) *comHeader {
	return newCOMObject(uintptr(unsafe.Pointer(&genericHandlerVtbl[0])), fn)
}

// IDropTarget 实现：将屏幕坐标转为宿主窗口客户区坐标后转发给 ICoreWebView2CompositionController3

func screenPointToClientPacked(hwnd w32.HWND, screenPt uintptr) uintptr {
	x := int(int32(uint32(screenPt)))
	y := int(int32(uint32(screenPt >> 32)))
	cx, cy, _ := w32.ScreenToClient(hwnd, x, y)
	return uintptr(uint32(int32(cx))) | uintptr(uint32(int32(cy)))<<32
}

var dropTargetVtbl = [7]uintptr{
	cbQueryInterface,
	cbAddRef,
	cbRelease,
	windows.NewCallback(func(this *comHeader, dataObj, keyState, screenPt uintptr, effect *uint32) uintptr {
		const eInvalidArg = 0x80070057
		if effect == nil {
			return eInvalidArg
		}
		entry := lookupCOMEntry(this)
		if entry == nil {
			*effect = 0
			return 0
		}
		h := entry.value.(*webview2Host)
		if h.closed || h.compCtrl3 == nil {
			*effect = 0
			return 0
		}
		clientPt := screenPointToClientPacked(h.hwnd, screenPt)
		cv3 := (*wvCompController3Vtbl)(h.compCtrl3.vtbl)
		outEffect := *effect
		hr, _, _ := syscall.SyscallN(
			cv3.DragEnter,
			uintptr(unsafe.Pointer(h.compCtrl3)),
			dataObj,
			uintptr(uint32(keyState)),
			clientPt,
			uintptr(unsafe.Pointer(&outEffect)),
		)
		if int32(hr) < 0 {
			*effect = 0
			return hr
		}
		*effect = outEffect
		return hr
	}),
	windows.NewCallback(func(this *comHeader, keyState, screenPt uintptr, effect *uint32) uintptr {
		const eInvalidArg = 0x80070057
		if effect == nil {
			return eInvalidArg
		}
		entry := lookupCOMEntry(this)
		if entry == nil {
			*effect = 0
			return 0
		}
		h := entry.value.(*webview2Host)
		if h.closed || h.compCtrl3 == nil {
			*effect = 0
			return 0
		}
		clientPt := screenPointToClientPacked(h.hwnd, screenPt)
		cv3 := (*wvCompController3Vtbl)(h.compCtrl3.vtbl)
		outEffect := *effect
		hr, _, _ := syscall.SyscallN(
			cv3.DragOver,
			uintptr(unsafe.Pointer(h.compCtrl3)),
			uintptr(uint32(keyState)),
			clientPt,
			uintptr(unsafe.Pointer(&outEffect)),
		)
		if int32(hr) < 0 {
			*effect = 0
			return hr
		}
		*effect = outEffect
		return hr
	}),
	windows.NewCallback(func(this *comHeader) uintptr {
		entry := lookupCOMEntry(this)
		if entry == nil {
			return 0
		}
		h := entry.value.(*webview2Host)
		if h.closed || h.compCtrl3 == nil {
			return 0
		}
		cv3 := (*wvCompController3Vtbl)(h.compCtrl3.vtbl)
		hr, _, _ := syscall.SyscallN(cv3.DragLeave, uintptr(unsafe.Pointer(h.compCtrl3)))
		return hr
	}),
	windows.NewCallback(func(this *comHeader, dataObj, keyState, screenPt uintptr, effect *uint32) uintptr {
		const eInvalidArg = 0x80070057
		if effect == nil {
			return eInvalidArg
		}
		entry := lookupCOMEntry(this)
		if entry == nil {
			*effect = 0
			return 0
		}
		h := entry.value.(*webview2Host)
		if h.closed || h.compCtrl3 == nil {
			*effect = 0
			return 0
		}
		clientPt := screenPointToClientPacked(h.hwnd, screenPt)
		cv3 := (*wvCompController3Vtbl)(h.compCtrl3.vtbl)
		outEffect := *effect
		hr, _, _ := syscall.SyscallN(
			cv3.Drop,
			uintptr(unsafe.Pointer(h.compCtrl3)),
			dataObj,
			uintptr(uint32(keyState)),
			clientPt,
			uintptr(unsafe.Pointer(&outEffect)),
		)
		if int32(hr) < 0 {
			*effect = 0
			return hr
		}
		*effect = outEffect
		return hr
	}),
}

// 远端 COM 接口定义：comObj 由原生 DLL/COM 分配，vtbl 指向只读虚表

type iUnknownVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
}

type comObj struct {
	vtbl unsafe.Pointer
}

func comCallRelease(obj *comObj) {
	if obj == nil {
		return
	}
	v := (*iUnknownVtbl)(obj.vtbl)
	_, _, _ = syscall.SyscallN(v.Release, uintptr(unsafe.Pointer(obj)))
}

func comCallAddRef(obj *comObj) {
	if obj == nil {
		return
	}
	v := (*iUnknownVtbl)(obj.vtbl)
	_, _, _ = syscall.SyscallN(v.AddRef, uintptr(unsafe.Pointer(obj)))
}

func comCallQueryInterface(obj *comObj, iid *windows.GUID) *comObj {
	if obj == nil {
		return nil
	}
	v := (*iUnknownVtbl)(obj.vtbl)
	var out *comObj
	hr, _, _ := syscall.SyscallN(v.QueryInterface, uintptr(unsafe.Pointer(obj)), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if int32(hr) < 0 {
		return nil
	}
	return out
}

// DirectComposition

type dcompDeviceVtbl struct {
	iUnknownVtbl
	Commit                  uintptr
	WaitForCommitCompletion uintptr
	GetFrameStatistics      uintptr
	CreateTargetForHwnd     uintptr
	CreateVisual            uintptr
}

type dcompTargetVtbl struct {
	iUnknownVtbl
	SetRoot uintptr
}

type dcompHost struct {
	device *comObj
	target *comObj
	visual *comObj
}

func newDCompHost(hwnd w32.HWND) (*dcompHost, error) {
	var device *comObj
	hr, _, _ := procDCompositionCreateDevice2.Call(0, uintptr(unsafe.Pointer(&iidDCompositionDevice)), uintptr(unsafe.Pointer(&device)))
	if int32(hr) < 0 || device == nil {
		return nil, syscall.Errno(hr)
	}
	dv := (*dcompDeviceVtbl)(device.vtbl)
	var target *comObj
	hr, _, _ = syscall.SyscallN(dv.CreateTargetForHwnd, uintptr(unsafe.Pointer(device)), uintptr(hwnd), 1, uintptr(unsafe.Pointer(&target)))
	if int32(hr) < 0 || target == nil {
		comCallRelease(device)
		return nil, syscall.Errno(hr)
	}
	var visual *comObj
	hr, _, _ = syscall.SyscallN(dv.CreateVisual, uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(&visual)))
	if int32(hr) < 0 || visual == nil {
		comCallRelease(target)
		comCallRelease(device)
		return nil, syscall.Errno(hr)
	}
	return &dcompHost{device: device, target: target, visual: visual}, nil
}

func (h *dcompHost) attach(compCtrl *comObj) error {
	if h == nil || compCtrl == nil {
		return errors.New("dcomp host not initialized")
	}
	cv := (*wvCompControllerVtbl)(compCtrl.vtbl)
	hr, _, _ := syscall.SyscallN(cv.PutRootVisualTarget, uintptr(unsafe.Pointer(compCtrl)), uintptr(unsafe.Pointer(h.visual)))
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	tv := (*dcompTargetVtbl)(h.target.vtbl)
	hr, _, _ = syscall.SyscallN(tv.SetRoot, uintptr(unsafe.Pointer(h.target)), uintptr(unsafe.Pointer(h.visual)))
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	dv := (*dcompDeviceVtbl)(h.device.vtbl)
	hr, _, _ = syscall.SyscallN(dv.Commit, uintptr(unsafe.Pointer(h.device)))
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	return nil
}

func (h *dcompHost) release() {
	if h == nil {
		return
	}
	comCallRelease(h.visual)
	comCallRelease(h.target)
	comCallRelease(h.device)
	h.visual, h.target, h.device = nil, nil, nil
}

// WebView2 vtable 定义（顺序与微软 WebView2 IDL 一致）

type wvEnvironment3Vtbl struct {
	iUnknownVtbl
	CreateCoreWebView2Controller            uintptr
	CreateWebResourceResponse               uintptr
	GetBrowserVersionString                 uintptr
	AddNewBrowserVersionAvailable           uintptr
	RemoveNewBrowserVersionAvailable        uintptr
	CreateWebResourceRequest                uintptr
	CreateCoreWebView2CompositionController uintptr
	CreateCoreWebView2PointerInfo           uintptr
}

type wvCompControllerVtbl struct {
	iUnknownVtbl
	GetRootVisualTarget uintptr
	PutRootVisualTarget uintptr
	SendMouseInput      uintptr
	SendPointerInput    uintptr
	GetCursor           uintptr
	GetSystemCursorId   uintptr
	AddCursorChanged    uintptr
	RemoveCursorChanged uintptr
}

type wvCompController3Vtbl struct {
	wvCompControllerVtbl
	GetAutomationProvider uintptr
	DragEnter             uintptr
	DragLeave             uintptr
	DragOver              uintptr
	Drop                  uintptr
}

type wvController2Vtbl struct {
	iUnknownVtbl
	GetIsVisible                      uintptr
	PutIsVisible                      uintptr
	GetBounds                         uintptr
	PutBounds                         uintptr
	GetZoomFactor                     uintptr
	PutZoomFactor                     uintptr
	AddZoomFactorChanged              uintptr
	RemoveZoomFactorChanged           uintptr
	SetBoundsAndZoomFactor            uintptr
	MoveFocus                         uintptr
	AddMoveFocusRequested             uintptr
	RemoveMoveFocusRequested          uintptr
	AddGotFocus                       uintptr
	RemoveGotFocus                    uintptr
	AddLostFocus                      uintptr
	RemoveLostFocus                   uintptr
	AddAcceleratorKeyPressed          uintptr
	RemoveAcceleratorKeyPressed       uintptr
	GetParentWindow                   uintptr
	PutParentWindow                   uintptr
	NotifyParentWindowPositionChanged uintptr
	Close                             uintptr
	GetCoreWebView2                   uintptr
	GetDefaultBackgroundColor         uintptr
	PutDefaultBackgroundColor         uintptr
}

type wvCoreVtbl struct {
	iUnknownVtbl
	GetSettings                            uintptr
	GetSource                              uintptr
	Navigate                               uintptr
	NavigateToString                       uintptr
	AddNavigationStarting                  uintptr
	RemoveNavigationStarting               uintptr
	AddContentLoading                      uintptr
	RemoveContentLoading                   uintptr
	AddSourceChanged                       uintptr
	RemoveSourceChanged                    uintptr
	AddHistoryChanged                      uintptr
	RemoveHistoryChanged                   uintptr
	AddNavigationCompleted                 uintptr
	RemoveNavigationCompleted              uintptr
	AddFrameNavigationStarting             uintptr
	RemoveFrameNavigationStarting          uintptr
	AddFrameNavigationCompleted            uintptr
	RemoveFrameNavigationCompleted         uintptr
	AddScriptDialogOpening                 uintptr
	RemoveScriptDialogOpening              uintptr
	AddPermissionRequested                 uintptr
	RemovePermissionRequested              uintptr
	AddProcessFailed                       uintptr
	RemoveProcessFailed                    uintptr
	AddScriptToExecuteOnDocumentCreated    uintptr
	RemoveScriptToExecuteOnDocumentCreated uintptr
	ExecuteScript                          uintptr
	CapturePreview                         uintptr
	Reload                                 uintptr
	PostWebMessageAsJSON                   uintptr
	PostWebMessageAsString                 uintptr
	AddWebMessageReceived                  uintptr
	RemoveWebMessageReceived               uintptr
}

type wvSettingsVtbl struct {
	iUnknownVtbl
	GetIsScriptEnabled                uintptr
	PutIsScriptEnabled                uintptr
	GetIsWebMessageEnabled            uintptr
	PutIsWebMessageEnabled            uintptr
	GetAreDefaultScriptDialogsEnabled uintptr
	PutAreDefaultScriptDialogsEnabled uintptr
	GetIsStatusBarEnabled             uintptr
	PutIsStatusBarEnabled             uintptr
	GetAreDevToolsEnabled             uintptr
	PutAreDevToolsEnabled             uintptr
	GetAreDefaultContextMenusEnabled  uintptr
	PutAreDefaultContextMenusEnabled  uintptr
	GetAreHostObjectsAllowed          uintptr
	PutAreHostObjectsAllowed          uintptr
	GetIsZoomControlEnabled           uintptr
	PutIsZoomControlEnabled           uintptr
	GetIsBuiltInErrorPageEnabled      uintptr
	PutIsBuiltInErrorPageEnabled      uintptr
}

type wvMessageArgsVtbl struct {
	iUnknownVtbl
	GetSource                uintptr
	GetWebMessageAsJSON      uintptr
	TryGetWebMessageAsString uintptr
}

// webview2Host 管理单个窗口的 WebView2 合成宿主与全部 COM 生命周期
type webview2Host struct {
	hwnd           w32.HWND
	dll            *windows.DLL
	env3           *comObj
	compCtrl       *comObj
	compCtrl3      *comObj
	ctrl           *comObj
	ctrl2          *comObj
	webview        *comObj
	dcomp          *dcompHost
	dropTarget     *comHeader
	dropRegistered bool
	ready          bool
	closed         bool
	bgColor        uint32
	onReady        func()
	onMessage      func(message, source string)
	onCursor       func(cursor w32.HCURSOR, systemID uint32)
	onError        func(err error)
	pendingURL     string
	pendingHTM     string
}

// webview2InitScript 在文档创建前注入 window._wails 环境与 postMessage 桥，兼容 splash.html 与 desktop.ts
const webview2InitScript = `(function(){
window._wails = window._wails || {};
window._wails.environment = { OS: 'windows', Debug: false };
if (window.chrome && window.chrome.webview) {
  window._wails.invoke = window.chrome.webview.postMessage.bind(window.chrome.webview);
}
window.dispatchEvent(new Event('wails:runtime-config-ready'));
})();`

func argbColor(a, r, g, b uint8) uint32 {
	// COREWEBVIEW2_COLOR 按字节序 A, R, G, B 排列
	return uint32(a) | uint32(r)<<8 | uint32(g)<<16 | uint32(b)<<24
}

func (h *webview2Host) registerDropTarget() {
	if h.hwnd == 0 || h.dropRegistered {
		return
	}
	target := newStrictCOMObject(uintptr(unsafe.Pointer(&dropTargetVtbl[0])), &iidDropTarget, h)
	hr, _, _ := procRegisterDragDrop.Call(uintptr(h.hwnd), uintptr(unsafe.Pointer(target)))
	if int32(hr) < 0 {
		comRelease(target)
		h.fail(fmt.Errorf("register WebView2 drop target: 0x%08x", uint32(hr)))
		return
	}
	h.dropTarget = target
	h.dropRegistered = true
}

func (h *webview2Host) revokeDropTarget() {
	if h.dropRegistered {
		h.dropRegistered = false
		if h.hwnd != 0 {
			_, _, _ = procRevokeDragDrop.Call(uintptr(h.hwnd))
		}
	}
	if h.dropTarget != nil {
		comRelease(h.dropTarget)
		h.dropTarget = nil
	}
}

func (h *webview2Host) start(userDataDir string, browserArgs []string) error {
	h.registerDropTarget()
	dllPath, err := findWebView2DLL()
	if err != nil {
		return err
	}
	dll, err := windows.LoadDLL(dllPath)
	if err != nil {
		return fmt.Errorf("load WebView2 runtime: %w", err)
	}
	createProc, err := dll.FindProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err != nil {
		dll.Release()
		return fmt.Errorf("find WebView2 entry: %w", err)
	}
	h.dll = dll

	userDataPtr, err := windows.UTF16PtrFromString(userDataDir)
	if err != nil {
		return err
	}
	optsObj := newDualCOMObject(
		uintptr(unsafe.Pointer(&envOptionsVtbl[0])),
		uintptr(unsafe.Pointer(&envOptions2Vtbl[0])),
		&iidEnvOptions,
		&iidEnvOptions2,
		&webview2EnvOptions{args: strings.Join(browserArgs, " ")},
	)
	defer comRelease(optsObj)

	envHandler := newInvokeHandler(func(hr, envAddr uintptr) {
		h.onEnvironmentCreated(hr, ptrFromRaw[comObj](envAddr))
	})
	defer comRelease(envHandler)

	preventWebView2Overrides()
	hr, _, callErr := createProc.Call(
		1,
		0,
		uintptr(unsafe.Pointer(userDataPtr)),
		uintptr(unsafe.Pointer(optsObj)),
		uintptr(unsafe.Pointer(envHandler)),
	)
	if int32(hr) < 0 {
		if callErr == nil || callErr == windows.ERROR_SUCCESS {
			callErr = syscall.Errno(hr)
		}
		return callErr
	}
	return nil
}

func (h *webview2Host) onEnvironmentCreated(hr uintptr, envObj *comObj) {
	if h.closed {
		return
	}
	if int32(hr) < 0 || envObj == nil {
		h.fail(fmt.Errorf("create WebView2 environment: 0x%08x", uint32(hr)))
		return
	}
	env := comCallQueryInterface(envObj, &iidEnvironment)
	if env == nil {
		h.fail(errors.New("query WebView2 environment"))
		return
	}
	env3 := comCallQueryInterface(env, &iidEnvironment3)
	comCallRelease(env)
	if env3 == nil {
		h.fail(errors.New("query WebView2 environment3"))
		return
	}
	h.env3 = env3

	ctrlHandler := newInvokeHandler(func(cHR, compAddr uintptr) {
		h.onCompositionControllerCreated(cHR, ptrFromRaw[comObj](compAddr))
	})
	defer comRelease(ctrlHandler)

	ev := (*wvEnvironment3Vtbl)(env3.vtbl)
	callHR, _, _ := syscall.SyscallN(ev.CreateCoreWebView2CompositionController, uintptr(unsafe.Pointer(env3)), uintptr(h.hwnd), uintptr(unsafe.Pointer(ctrlHandler)))
	if int32(callHR) < 0 {
		h.fail(fmt.Errorf("create WebView2 composition controller: 0x%08x", uint32(callHR)))
	}
}

func (h *webview2Host) onCompositionControllerCreated(hr uintptr, compCtrl *comObj) {
	if h.closed {
		return
	}
	if int32(hr) < 0 || compCtrl == nil {
		h.fail(fmt.Errorf("WebView2 composition controller callback: 0x%08x", uint32(hr)))
		return
	}
	comCallAddRef(compCtrl)
	h.compCtrl = compCtrl
	h.compCtrl3 = comCallQueryInterface(compCtrl, &iidCompController3)

	dcomp, err := newDCompHost(h.hwnd)
	if err != nil {
		h.fail(fmt.Errorf("init DirectComposition: %w", err))
		return
	}
	if err := dcomp.attach(compCtrl); err != nil {
		dcomp.release()
		h.fail(fmt.Errorf("attach DirectComposition visual: %w", err))
		return
	}
	h.dcomp = dcomp

	ctrl := comCallQueryInterface(compCtrl, &iidController)
	if ctrl == nil {
		h.fail(errors.New("query WebView2 controller"))
		return
	}
	h.ctrl = ctrl
	h.ctrl2 = comCallQueryInterface(ctrl, &iidController2)
	if h.ctrl2 != nil {
		cv2 := (*wvController2Vtbl)(h.ctrl2.vtbl)
		_, _, _ = syscall.SyscallN(cv2.PutDefaultBackgroundColor, uintptr(unsafe.Pointer(h.ctrl2)), uintptr(h.bgColor))
	}

	cv := (*wvController2Vtbl)(ctrl.vtbl)
	var wv *comObj
	getHR, _, _ := syscall.SyscallN(cv.GetCoreWebView2, uintptr(unsafe.Pointer(ctrl)), uintptr(unsafe.Pointer(&wv)))
	if int32(getHR) < 0 || wv == nil {
		h.fail(fmt.Errorf("get CoreWebView2: 0x%08x", uint32(getHR)))
		return
	}
	h.webview = wv

	h.configureSettings()
	h.registerEvents()
	h.resizeToClient(0)
	_, _, _ = syscall.SyscallN(cv.PutIsVisible, uintptr(unsafe.Pointer(ctrl)), 1)
	_, _, _ = syscall.SyscallN(cv.MoveFocus, uintptr(unsafe.Pointer(ctrl)), 0)
	h.registerInitScript()
}

func (h *webview2Host) registerInitScript() {
	scriptPtr, err := windows.UTF16PtrFromString(webview2InitScript)
	if err != nil {
		h.fail(fmt.Errorf("encode WebView2 init script: %w", err))
		return
	}
	scriptHandler := newInvokeHandler(func(hr, _ uintptr) {
		h.onInitScriptAdded(hr)
	})
	defer comRelease(scriptHandler)

	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	callHR, _, _ := syscall.SyscallN(
		wvt.AddScriptToExecuteOnDocumentCreated,
		uintptr(unsafe.Pointer(h.webview)),
		uintptr(unsafe.Pointer(scriptPtr)),
		uintptr(unsafe.Pointer(scriptHandler)),
	)
	if int32(callHR) < 0 {
		h.fail(fmt.Errorf("add WebView2 init script: 0x%08x", uint32(callHR)))
	}
}

func (h *webview2Host) onInitScriptAdded(hr uintptr) {
	if h.closed || h.webview == nil {
		return
	}
	if int32(hr) < 0 {
		h.fail(fmt.Errorf("register WebView2 init script: 0x%08x", uint32(hr)))
		return
	}
	h.ready = true
	if h.pendingURL != "" {
		h.navigate(h.pendingURL)
	} else if h.pendingHTM != "" {
		h.navigateToString(h.pendingHTM)
	}
	if h.onReady != nil {
		h.onReady()
	}
}

func (h *webview2Host) configureSettings() {
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	var settings *comObj
	hr, _, _ := syscall.SyscallN(wvt.GetSettings, uintptr(unsafe.Pointer(h.webview)), uintptr(unsafe.Pointer(&settings)))
	if int32(hr) < 0 || settings == nil {
		return
	}
	defer comCallRelease(settings)
	sv := (*wvSettingsVtbl)(settings.vtbl)
	p := uintptr(unsafe.Pointer(settings))
	_, _, _ = syscall.SyscallN(sv.PutIsScriptEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutIsWebMessageEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutAreDefaultScriptDialogsEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutIsStatusBarEnabled, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutAreDevToolsEnabled, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutAreDefaultContextMenusEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutAreHostObjectsAllowed, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutIsZoomControlEnabled, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutIsBuiltInErrorPageEnabled, p, 1)
}

func (h *webview2Host) registerEvents() {
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	wvPtr := uintptr(unsafe.Pointer(h.webview))

	msgHandler := newInvokeHandler(func(_, argsAddr uintptr) {
		if h.closed || argsAddr == 0 || h.onMessage == nil {
			return
		}
		argsObj := ptrFromRaw[comObj](argsAddr)
		av := (*wvMessageArgsVtbl)(argsObj.vtbl)
		var msgPtr *uint16
		hr, _, _ := syscall.SyscallN(av.TryGetWebMessageAsString, argsAddr, uintptr(unsafe.Pointer(&msgPtr)))
		if int32(hr) < 0 || msgPtr == nil {
			return
		}
		message := windows.UTF16PtrToString(msgPtr)
		windows.CoTaskMemFree(unsafe.Pointer(msgPtr))
		var srcPtr *uint16
		source := ""
		if sHR, _, _ := syscall.SyscallN(av.GetSource, argsAddr, uintptr(unsafe.Pointer(&srcPtr))); int32(sHR) >= 0 && srcPtr != nil {
			source = windows.UTF16PtrToString(srcPtr)
			windows.CoTaskMemFree(unsafe.Pointer(srcPtr))
		}
		h.onMessage(message, source)
	})
	var msgToken int64
	_, _, _ = syscall.SyscallN(wvt.AddWebMessageReceived, wvPtr, uintptr(unsafe.Pointer(msgHandler)), uintptr(unsafe.Pointer(&msgToken)))
	comRelease(msgHandler)

	cursorHandler := newInvokeHandler(func(senderAddr, _ uintptr) {
		if h.closed || senderAddr == 0 || h.onCursor == nil {
			return
		}
		senderObj := ptrFromRaw[comObj](senderAddr)
		cv := (*wvCompControllerVtbl)(senderObj.vtbl)
		var cur w32.HCURSOR
		var sysID uint32
		_, _, _ = syscall.SyscallN(cv.GetCursor, senderAddr, uintptr(unsafe.Pointer(&cur)))
		_, _, _ = syscall.SyscallN(cv.GetSystemCursorId, senderAddr, uintptr(unsafe.Pointer(&sysID)))
		h.onCursor(cur, sysID)
	})
	var cursorToken int64
	ccv := (*wvCompControllerVtbl)(h.compCtrl.vtbl)
	_, _, _ = syscall.SyscallN(ccv.AddCursorChanged, uintptr(unsafe.Pointer(h.compCtrl)), uintptr(unsafe.Pointer(cursorHandler)), uintptr(unsafe.Pointer(&cursorToken)))
	comRelease(cursorHandler)
}

func (h *webview2Host) navigate(target string) {
	h.pendingURL = target
	h.pendingHTM = ""
	if !h.ready || h.webview == nil || h.closed {
		return
	}
	ptr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return
	}
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	_, _, _ = syscall.SyscallN(wvt.Navigate, uintptr(unsafe.Pointer(h.webview)), uintptr(unsafe.Pointer(ptr)))
}

func (h *webview2Host) navigateToString(html string) {
	h.pendingHTM = html
	if !h.ready || h.webview == nil || h.closed {
		return
	}
	ptr, err := windows.UTF16PtrFromString(html)
	if err != nil {
		return
	}
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	_, _, _ = syscall.SyscallN(wvt.NavigateToString, uintptr(unsafe.Pointer(h.webview)), uintptr(unsafe.Pointer(ptr)))
}

func (h *webview2Host) resizeToClient(bottomPad int32) {
	if h.ctrl == nil || h.closed || h.hwnd == 0 {
		return
	}
	rect := w32.GetClientRect(h.hwnd)
	if rect == nil {
		return
	}
	bounds := *rect
	if bounds.Bottom-bounds.Top > bottomPad {
		bounds.Bottom -= bottomPad
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.PutBounds, uintptr(unsafe.Pointer(h.ctrl)), uintptr(unsafe.Pointer(&bounds)))
}

func (h *webview2Host) setVisible(visible bool) {
	if h.ctrl == nil || h.closed {
		return
	}
	var v uintptr
	if visible {
		v = 1
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.PutIsVisible, uintptr(unsafe.Pointer(h.ctrl)), v)
}

func (h *webview2Host) moveFocus() {
	if h.ctrl == nil || h.closed {
		return
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.MoveFocus, uintptr(unsafe.Pointer(h.ctrl)), 0)
}

func (h *webview2Host) notifyPositionChanged() {
	if h.ctrl == nil || h.closed {
		return
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.NotifyParentWindowPositionChanged, uintptr(unsafe.Pointer(h.ctrl)))
}

func (h *webview2Host) sendMouseInput(kind, virtualKeys, mouseData uint32, x, y int32) bool {
	if h.compCtrl == nil || h.closed {
		return false
	}
	packedPoint := uintptr(uint32(x)) | uintptr(uint32(y))<<32
	cv := (*wvCompControllerVtbl)(h.compCtrl.vtbl)
	hr, _, _ := syscall.SyscallN(cv.SendMouseInput, uintptr(unsafe.Pointer(h.compCtrl)), uintptr(kind), uintptr(virtualKeys), uintptr(mouseData), packedPoint)
	return int32(hr) >= 0
}

func (h *webview2Host) close() {
	if h.closed {
		return
	}
	h.closed = true
	h.ready = false
	h.revokeDropTarget()
	if h.ctrl != nil {
		cv := (*wvController2Vtbl)(h.ctrl.vtbl)
		_, _, _ = syscall.SyscallN(cv.Close, uintptr(unsafe.Pointer(h.ctrl)))
	}
	comCallRelease(h.webview)
	comCallRelease(h.ctrl2)
	comCallRelease(h.ctrl)
	comCallRelease(h.compCtrl3)
	comCallRelease(h.compCtrl)
	comCallRelease(h.env3)
	h.webview, h.ctrl2, h.ctrl, h.compCtrl3, h.compCtrl, h.env3 = nil, nil, nil, nil, nil, nil
	if h.dcomp != nil {
		h.dcomp.release()
		h.dcomp = nil
	}
	if h.dll != nil {
		if canUnload, err := h.dll.FindProc("DllCanUnloadNow"); err == nil {
			if r, _, _ := canUnload.Call(); r == 0 {
				h.dll.Release()
			}
		}
		h.dll = nil
	}
}

func (h *webview2Host) fail(err error) {
	if h.onError != nil {
		h.onError(err)
	}
}

// IFileOpenDialog：选择文件夹的系统模态对话框

type fileDialogVtbl struct {
	iUnknownVtbl
	Show                uintptr
	SetFileTypes        uintptr
	SetFileTypeIndex    uintptr
	GetFileTypeIndex    uintptr
	Advise              uintptr
	Unadvise            uintptr
	SetOptions          uintptr
	GetOptions          uintptr
	SetDefaultFolder    uintptr
	SetFolder           uintptr
	GetFolder           uintptr
	GetCurrentSelection uintptr
	SetFileName         uintptr
	GetFileName         uintptr
	SetTitle            uintptr
	SetOkButtonLabel    uintptr
	SetFileNameLabel    uintptr
	GetResult           uintptr
}

type shellItemVtbl struct {
	iUnknownVtbl
	BindToHandler  uintptr
	GetParent      uintptr
	GetDisplayName uintptr
}

// pickFolderDialog 在调用线程上显示 Windows 文件夹选择对话框，取消时返回空串
func pickFolderDialog(owner w32.HWND, start string) (string, error) {
	const (
		clsctxInprocServer = 0x1
		fosPickFolders     = 0x20
		fosForceFileSystem = 0x40
		sigdnFileSysPath   = 0x80058000
		hrErrorCancelled   = 0x800704C7
	)
	var dlg *comObj
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidFileOpenDialog)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidFileOpenDialog)),
		uintptr(unsafe.Pointer(&dlg)),
	)
	if int32(hr) < 0 || dlg == nil {
		return "", syscall.Errno(hr)
	}
	defer comCallRelease(dlg)
	vtbl := (*fileDialogVtbl)(dlg.vtbl)
	dlgPtr := uintptr(unsafe.Pointer(dlg))

	var opts uint32
	_, _, _ = syscall.SyscallN(vtbl.GetOptions, dlgPtr, uintptr(unsafe.Pointer(&opts)))
	opts |= fosPickFolders | fosForceFileSystem
	_, _, _ = syscall.SyscallN(vtbl.SetOptions, dlgPtr, uintptr(opts))

	if start != "" {
		if abs, err := filepath.Abs(start); err == nil {
			if ptr, err := windows.UTF16PtrFromString(abs); err == nil {
				var folderItem *comObj
				sHR, _, _ := procSHCreateItemFromPath.Call(
					uintptr(unsafe.Pointer(ptr)),
					0,
					uintptr(unsafe.Pointer(&iidShellItem)),
					uintptr(unsafe.Pointer(&folderItem)),
				)
				if int32(sHR) >= 0 && folderItem != nil {
					_, _, _ = syscall.SyscallN(vtbl.SetFolder, dlgPtr, uintptr(unsafe.Pointer(folderItem)))
					comCallRelease(folderItem)
				}
			}
		}
	}

	hr, _, _ = syscall.SyscallN(vtbl.Show, dlgPtr, uintptr(owner))
	if uint32(hr) == hrErrorCancelled {
		return "", nil
	}
	if int32(hr) < 0 {
		return "", syscall.Errno(hr)
	}

	var resultItem *comObj
	hr, _, _ = syscall.SyscallN(vtbl.GetResult, dlgPtr, uintptr(unsafe.Pointer(&resultItem)))
	if int32(hr) < 0 || resultItem == nil {
		return "", syscall.Errno(hr)
	}
	defer comCallRelease(resultItem)

	sv := (*shellItemVtbl)(resultItem.vtbl)
	var pathPtr *uint16
	hr, _, _ = syscall.SyscallN(sv.GetDisplayName, uintptr(unsafe.Pointer(resultItem)), sigdnFileSysPath, uintptr(unsafe.Pointer(&pathPtr)))
	if int32(hr) < 0 || pathPtr == nil {
		return "", syscall.Errno(hr)
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(pathPtr))
	return filepath.Clean(windows.UTF16PtrToString(pathPtr)), nil
}
