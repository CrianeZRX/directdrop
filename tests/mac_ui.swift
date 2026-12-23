// 供 mac_smoke.py 使用：用真实的鼠标事件操作窗口。
//   mac_ui windows <pid>              列出这个进程在屏幕上的窗口：层级 x y 宽 高
//   mac_ui click <x> <y>              点一下
//   mac_ui double <x> <y>             双击
//   mac_ui move <x> <y> <dx> <dy>     在 (x, y) 按住，移动这么远再松开
//   mac_ui escape                     按 Esc
//   mac_ui drag <x> <y> <文件>...     从一个小窗口把文件拖到 (x, y)；输出对方接受的操作
//   mac_ui web <样式>                  打开一个最简单的网页窗口作对照：plain、full（内容延伸到标题栏）、nested（网页外面多一层视图）
// 坐标原点在屏幕左上角。
import Cocoa
import WebKit

let args = CommandLine.arguments

func post(_ type: CGEventType, _ p: CGPoint, clicks: Int64 = 1) {
    let e = CGEvent(mouseEventSource: nil, mouseType: type, mouseCursorPosition: p, mouseButton: .left)
    e?.setIntegerValueField(.mouseEventClickState, value: clicks)
    e?.post(tap: .cghidEventTap)
    usleep(30_000)
}

final class Source: NSView, NSDraggingSource {
    var urls: [URL] = []
    override func draw(_ r: NSRect) { NSColor.systemOrange.setFill(); r.fill() }
    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
    override func mouseDown(with e: NSEvent) {
        let items = urls.map { u -> NSDraggingItem in
            let i = NSDraggingItem(pasteboardWriter: u as NSURL)
            i.setDraggingFrame(bounds, contents: NSWorkspace.shared.icon(forFile: u.path))
            return i
        }
        beginDraggingSession(with: items, event: e, source: self)
    }
    func draggingSession(_ s: NSDraggingSession, sourceOperationMaskFor c: NSDraggingContext) -> NSDragOperation { .copy }
    func draggingSession(_ s: NSDraggingSession, endedAt p: NSPoint, operation: NSDragOperation) {
        print(operation.contains(.copy) ? "copy" : "rejected")
        exit(operation.contains(.copy) ? 0 : 1)
    }
}

switch args[1] {
case "windows":
    let list = CGWindowListCopyWindowInfo([.optionOnScreenOnly], kCGNullWindowID) as! [[String: Any]]
    for w in list where w[kCGWindowOwnerPID as String] as? Int == Int(args[2]) {
        let b = w[kCGWindowBounds as String] as! [String: Any]
        let n = ["X", "Y", "Width", "Height"].map { Int((b[$0] as! NSNumber).doubleValue) }
        print(w[kCGWindowLayer as String] as! Int, n[0], n[1], n[2], n[3])
    }
case "click":
    let p = CGPoint(x: Double(args[2])!, y: Double(args[3])!)
    post(.mouseMoved, p); post(.leftMouseDown, p); post(.leftMouseUp, p)
case "double":
    let p = CGPoint(x: Double(args[2])!, y: Double(args[3])!)
    post(.mouseMoved, p)
    for n in 1...2 { post(.leftMouseDown, p, clicks: Int64(n)); post(.leftMouseUp, p, clicks: Int64(n)) }
case "move":
    let n = args[2...5].map { Double($0)! }
    let from = CGPoint(x: n[0], y: n[1])
    post(.mouseMoved, from); post(.leftMouseDown, from)
    usleep(200_000)
    for i in 1...20 { post(.leftMouseDragged, CGPoint(x: n[0] + n[2] * Double(i) / 20, y: n[1] + n[3] * Double(i) / 20)) }
    usleep(200_000)
    post(.leftMouseUp, CGPoint(x: n[0] + n[2], y: n[1] + n[3]))
case "escape":
    for down in [true, false] { CGEvent(keyboardEventSource: nil, virtualKey: 53, keyDown: down)?.post(tap: .cghidEventTap); usleep(100_000) }
case "web":
    let app = NSApplication.shared
    app.setActivationPolicy(.regular)
    let r = NSRect(x: 0, y: 0, width: 600, height: 420)
    let w = NSWindow(contentRect: r, styleMask: [.titled, .closable, .resizable], backing: .buffered, defer: false)
    if args[2] != "plain" { w.styleMask.insert(.fullSizeContentView); w.titlebarAppearsTransparent = true }
    let web = WKWebView(frame: r)
    if args[2] == "nested" {
        let box = NSView(frame: r)
        web.autoresizingMask = [.width, .height]
        box.addSubview(web)
        w.contentView = box
    } else {
        w.contentView = web
    }
    web.loadHTMLString("<body style='background:#eef;font:40px sans-serif;padding:80px 30px'>对照网页 Reference</body>", baseURL: nil)
    w.center()
    w.makeKeyAndOrderFront(nil)
    app.activate(ignoringOtherApps: true)
    app.run()
case "drag":
    let to = CGPoint(x: Double(args[2])!, y: Double(args[3])!)
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    let top = NSScreen.screens[0].frame.height
    let w = NSWindow(contentRect: NSRect(x: 20, y: top - 140, width: 64, height: 64), styleMask: .borderless, backing: .buffered, defer: false)
    let v = Source(frame: NSRect(x: 0, y: 0, width: 64, height: 64))
    v.urls = args[4...].map { URL(fileURLWithPath: $0) }
    w.contentView = v
    w.level = .floating
    w.orderFrontRegardless()
    let from = CGPoint(x: 52, y: 108)
    DispatchQueue.global().asyncAfter(deadline: .now() + 1) {
        post(.mouseMoved, from); post(.leftMouseDown, from)
        for i in 1...25 {
            let t = Double(i) / 25
            post(.leftMouseDragged, CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t))
        }
        usleep(500_000)
        if let shot = ProcessInfo.processInfo.environment["SHOT"] {
            let p = Process()
            p.launchPath = "/usr/sbin/screencapture"; p.arguments = ["-x", shot]
            p.launch(); p.waitUntilExit()
        }
        post(.leftMouseDragged, to); post(.leftMouseUp, to)
        sleep(5)
        print("timeout"); exit(2)
    }
    app.run()
default:
    exit(64)
}
