//go:build desktop

package desktop

// #cgo CFLAGS: -x objective-c
// #include <Cocoa/Cocoa.h>
// static void dockSetVisible(int visible) {
//   NSImage *icon = [NSApp applicationIconImage];
//   [NSApp setActivationPolicy:visible ? NSApplicationActivationPolicyRegular : NSApplicationActivationPolicyAccessory];
//   if (visible) {
//     for (int second = 0; second <= 3; second++) {
//       dispatch_after(dispatch_time(DISPATCH_TIME_NOW, second * NSEC_PER_SEC), dispatch_get_main_queue(), ^{ [NSApp setApplicationIconImage:icon]; });
//     }
//   }
//   [NSApp activateIgnoringOtherApps:YES];
// }
// static void dockActivate(void) { [NSApp activateIgnoringOtherApps:YES]; }
import "C"

import "github.com/wailsapp/wails/v3/pkg/application"

// setDockIcon 在主线程切换 Dock 图标的显示，隐藏后应用只保留菜单栏图标，当前窗口留在前台
// 约束：系统在显示后才建好 Dock 图标并换成应用包里的图标，显示后 0、1、2、3 秒各设回一次应用图标
func setDockIcon(visible bool) {
	application.InvokeSync(func() {
		flag := C.int(0)
		if visible {
			flag = 1
		}
		C.dockSetVisible(flag)
	})
}

// activateApp 把应用带到前台，不显示 Dock 图标时窗口也能获得焦点
func activateApp() {
	application.InvokeSync(func() { C.dockActivate() })
}
