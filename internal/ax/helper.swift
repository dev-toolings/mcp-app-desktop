// Accessibility helper of mcp-app-desktop's ax backend: the macOS calls that a
// pure Go binary cannot make. It reads one JSON request per line on stdin and
// answers one JSON line on stdout:
//
//   {"id":1,"cmd":"snapshot","pid":123,"wid":456}
//   {"id":1,"ok":true,"result":{…}}  |  {"id":1,"ok":false,"error":{"code":"…","message":"…"}}
//
// Elements are named by a number that stays theirs for as long as the helper
// lives: the same button keeps its number from one snapshot to the next, so a
// ref read earlier still designates it, and a diff compares elements rather
// than positions. A number whose element is gone answers `stale`.
//
// Requests run one at a time on the main queue; stdin is read on a background
// thread so the run loop keeps NSWorkspace current. The helper exits with its
// stdin, so it never outlives the server.

import AppKit
import ApplicationServices
import Carbon.HIToolbox
import Foundation

struct Failure: Error {
  let code: String
  let message: String
}

func failure(_ code: String, _ message: String) -> Failure { Failure(code: code, message: message) }

// Private but stable since 10.x (yabai, AltTab and Hammerspoon rely on it):
// maps an AX window to its CGWindowID, which captures and occlusion need.
@_silgen_name("_AXUIElementGetWindow") @discardableResult
func _AXUIElementGetWindow(_ element: AXUIElement, _ wid: inout CGWindowID) -> AXError

// Bounds every attribute read: a hung application must not hang the helper.
let messagingTimeout: Float = 1.5
let maxDepth = 120
let maxString = 4000

// MARK: - Output

func send(_ object: [String: Any]) {
  var payload = object
  if !JSONSerialization.isValidJSONObject(payload) {
    payload = ["id": object["id"] ?? 0, "ok": false,
               "error": ["code": "internal", "message": "the answer is not serializable"]]
  }
  guard var data = try? JSONSerialization.data(withJSONObject: payload, options: []) else { return }
  data.append(0x0A)
  FileHandle.standardOutput.write(data)
}

// MARK: - AX primitives

func axFailure(_ err: AXError, _ what: String) -> Failure {
  switch err {
  case .apiDisabled: return failure("not_trusted", what)
  case .invalidUIElement: return failure("stale", "\(what): the element no longer exists")
  case .cannotComplete: return failure("cannot_complete", "\(what): the application did not answer (busy, hung or quitting)")
  case .actionUnsupported, .attributeUnsupported, .noValue:
    return failure("unsupported", "\(what): this element does not support it")
  default: return failure("ax_error", "\(what): AXError \(err.rawValue)")
  }
}

func appElement(_ pid: pid_t) -> AXUIElement {
  let app = AXUIElementCreateApplication(pid)
  AXUIElementSetMessagingTimeout(app, messagingTimeout)
  return app
}

func copyAttr(_ e: AXUIElement, _ name: String) -> (CFTypeRef?, AXError) {
  var value: CFTypeRef?
  let err = AXUIElementCopyAttributeValue(e, name as CFString, &value)
  return (err == .success ? value : nil, err)
}

func str(_ value: CFTypeRef?) -> String? {
  guard let value else { return nil }
  if let s = value as? String { return clip(s) }
  if let a = value as? NSAttributedString { return clip(a.string) }
  if let u = value as? URL { return clip(u.absoluteString) }
  return nil
}

func stringAttr(_ e: AXUIElement, _ name: String) -> String? { str(copyAttr(e, name).0) }

func clip(_ s: String) -> String { s.count > maxString ? String(s.prefix(maxString)) + "…" : s }

func asElement(_ value: CFTypeRef?) -> AXUIElement? {
  guard let value, CFGetTypeID(value) == AXUIElementGetTypeID() else { return nil }
  return (value as! AXUIElement)
}

func axValue(_ value: CFTypeRef?, _ type: AXValueType) -> AXValue? {
  guard let value, CFGetTypeID(value) == AXValueGetTypeID() else { return nil }
  let v = value as! AXValue
  return AXValueGetType(v) == type ? v : nil
}

func point(_ value: CFTypeRef?) -> CGPoint? {
  guard let v = axValue(value, .cgPoint) else { return nil }
  var p = CGPoint.zero
  return AXValueGetValue(v, .cgPoint, &p) ? p : nil
}

func size(_ value: CFTypeRef?) -> CGSize? {
  guard let v = axValue(value, .cgSize) else { return nil }
  var s = CGSize.zero
  return AXValueGetValue(v, .cgSize, &s) ? s : nil
}

func frame(_ e: AXUIElement) -> CGRect? {
  guard let p = point(copyAttr(e, kAXPositionAttribute).0), let s = size(copyAttr(e, kAXSizeAttribute).0) else { return nil }
  return CGRect(origin: p, size: s)
}

func finite(_ x: CGFloat) -> Double { x.isFinite ? Double(x) : 0 }

func rectJSON(_ r: CGRect) -> [String: Any] {
  ["x": finite(r.origin.x), "y": finite(r.origin.y), "w": finite(r.size.width), "h": finite(r.size.height)]
}

func windowNumber(_ window: AXUIElement) -> Int {
  var wid: CGWindowID = 0
  return _AXUIElementGetWindow(window, &wid) == .success ? Int(wid) : 0
}

func actionNames(_ e: AXUIElement) -> [String] {
  var actions: CFArray?
  guard AXUIElementCopyActionNames(e, &actions) == .success else { return [] }
  return actions as? [String] ?? []
}

// MARK: - Requests

typealias Request = [String: Any]

func requireTrusted() throws {
  guard AXIsProcessTrusted() else { throw failure("not_trusted", "") }
}

func intArg(_ req: Request, _ key: String, _ def: Int? = nil) throws -> Int {
  if let n = req[key] as? NSNumber { return n.intValue }
  if let def { return def }
  throw failure("bad_request", "missing integer field \(key)")
}

func doubleArg(_ req: Request, _ key: String, _ def: Double? = nil) throws -> Double {
  if let n = req[key] as? NSNumber, n.doubleValue.isFinite { return n.doubleValue }
  if let def { return def }
  throw failure("bad_request", "missing number field \(key)")
}

func stringArg(_ req: Request, _ key: String) throws -> String {
  if let s = req[key] as? String { return s }
  throw failure("bad_request", "missing string field \(key)")
}

func pidArg(_ req: Request) throws -> pid_t {
  let pid = pid_t(try intArg(req, "pid"))
  guard pid > 0, kill(pid, 0) == 0 else { throw failure("no_app", "no running application with pid \(pid)") }
  return pid
}

// MARK: - Windows

func windowsOf(_ pid: pid_t) throws -> [AXUIElement] {
  let app = appElement(pid)
  let (value, err) = copyAttr(app, kAXWindowsAttribute)
  if err == .noValue { return [] }
  if err != .success { throw axFailure(err, "reading the windows of pid \(pid)") }
  var windows = (value as? [AXUIElement]) ?? []
  // The focused window first, then the main one: index 0 is what the user has.
  for key in [kAXMainWindowAttribute, kAXFocusedWindowAttribute] {
    guard let w = asElement(copyAttr(app, key).0), let i = windows.firstIndex(where: { CFEqual($0, w) }) else { continue }
    windows.insert(windows.remove(at: i), at: 0)
  }
  return windows
}

func targetWindow(_ req: Request) throws -> (pid_t, AXUIElement) {
  try requireTrusted()
  let pid = try pidArg(req)
  let wid = try intArg(req, "wid")
  guard let w = try windowsOf(pid).first(where: { windowNumber($0) == wid }) else {
    throw failure("no_window", "the window is closed, or on another Space")
  }
  return (pid, w)
}

func windowInfo(_ w: AXUIElement) -> Request {
  var info: Request = [
    "wid": windowNumber(w), "title": stringAttr(w, kAXTitleAttribute) ?? "",
    "minimized": (copyAttr(w, kAXMinimizedAttribute).0 as? Bool) ?? false,
  ]
  if let f = frame(w) { info["frame"] = rectJSON(f) }
  return info
}

func windows(_ req: Request) throws -> Any {
  try requireTrusted()
  return try windowsOf(try pidArg(req)).map(windowInfo)
}

// MARK: - Elements

struct Key: Hashable {
  let e: AXUIElement
  static func == (a: Key, b: Key) -> Bool { CFEqual(a.e, b.e) }
  func hash(into h: inout Hasher) { h.combine(CFHash(e)) }
}

var numbers: [Key: Int] = [:]
var elements: [Int: AXUIElement] = [:]
var lastNumber = 0
// Beyond this many, the elements missing from the snapshot at hand are
// forgotten: a long session on a list that keeps re-rendering stays bounded.
let maxElements = 60_000

func number(_ e: AXUIElement) -> Int {
  let key = Key(e: e)
  if let n = numbers[key] { return n }
  lastNumber += 1
  numbers[key] = lastNumber
  elements[lastNumber] = e
  return lastNumber
}

func forget(except seen: Set<Int>) {
  guard elements.count > maxElements else { return }
  numbers = numbers.filter { seen.contains($0.value) }
  elements = elements.filter { seen.contains($0.key) }
}

func element(_ req: Request) throws -> (pid_t, AXUIElement) {
  try requireTrusted()
  let pid = try pidArg(req)
  guard let e = elements[try intArg(req, "el")] else {
    throw failure("stale", "the element is not known any more")
  }
  return (pid, e)
}

// MARK: - Snapshot

let attributes: [String] = [
  kAXRoleAttribute, kAXSubroleAttribute, kAXTitleAttribute, kAXDescriptionAttribute,
  kAXValueAttribute, "AXDOMIdentifier", kAXIdentifierAttribute, kAXPlaceholderValueAttribute,
  kAXHelpAttribute, kAXEnabledAttribute, kAXFocusedAttribute, kAXSelectedAttribute,
  kAXPositionAttribute, kAXSizeAttribute, kAXURLAttribute, kAXChildrenAttribute,
]

func snapshot(_ req: Request) throws -> Any {
  let (_, root) = try targetWindow(req)
  let maxNodes = max(1, try intArg(req, "max_nodes", 6000))
  let deadline = Date().addingTimeInterval(Double(try intArg(req, "budget_ms", 15000)) / 1000)
  let names = attributes as CFArray
  var nodes: [Request] = []
  var seen = Set<Int>()
  var truncated = false
  var stack: [(AXUIElement, Int, Int, Bool)] = [(root, -1, 0, false)]
  while let (e, parent, depth, inListbox) = stack.popLast() {
    if nodes.count >= maxNodes || Date() > deadline { truncated = true; break }
    var raw: CFArray?
    let err = AXUIElementCopyMultipleAttributeValues(e, names, AXCopyMultipleAttributeOptions(rawValue: 0), &raw)
    if err != .success {
      // A child may vanish while the tree is read; the window itself may not.
      if parent < 0 { throw axFailure(err, "reading the window") }
      continue
    }
    let values = (raw as? [AnyObject]) ?? []
    func v(_ i: Int) -> CFTypeRef? {
      guard i < values.count else { return nil }
      let x = values[i] as CFTypeRef
      return axValue(x, .axError) != nil || CFGetTypeID(x) == CFNullGetTypeID() ? nil : x
    }
    let n = number(e)
    guard seen.insert(n).inserted else { continue } // reachable twice (a table's columns repeat its cells)
    let role = str(v(0)) ?? ""
    var node: Request = ["el": n, "p": parent, "r": role]
    for (i, key) in [(1, "sr"), (2, "t"), (3, "ds"), (5, "dom"), (6, "id"), (7, "ph"), (8, "h"), (14, "u")] {
      if let s = str(v(i)), !s.isEmpty { node[key] = s }
    }
    if let value = v(4) {
      if let s = str(value) { if !s.isEmpty { node["v"] = s } }
      else if let num = value as? NSNumber, num.doubleValue.isFinite { node["num"] = num.doubleValue }
    }
    if (v(9) as? Bool) == false { node["off"] = true }
    if (v(10) as? Bool) == true { node["f"] = true }
    if (v(11) as? Bool) == true { node["s"] = true }
    if let p = point(v(12)), let s = size(v(13)) { node["b"] = rectJSON(CGRect(origin: p, size: s)) }
    // Chromium reports a listbox option as plain text: only the press action
    // tells it from the heading of its group.
    if inListbox, role == "AXStaticText", actionNames(e).contains(kAXPressAction) { node["opt"] = true }
    let me = nodes.count
    nodes.append(node)
    if depth < maxDepth, let children = v(15) as? [AXUIElement] {
      let listbox = role == "AXList" ? node["sr"] == nil : inListbox && role == "AXGroup"
      for child in children.reversed() { stack.append((child, me, depth + 1, listbox)) }
    }
  }
  forget(except: seen)
  return ["window": windowInfo(root), "nodes": nodes, "truncated": truncated] as Request
}

// MARK: - Accessibility actions (no pointer, no focus taken)

// press runs the element's own action, or that of the nearest ancestor that
// has one: the text of a card is not pressable, the card is.
func press(_ req: Request) throws -> Any {
  let (_, target) = try element(req)
  let action = try stringArg(req, "action")
  var e = target
  for _ in 0..<12 {
    if actionNames(e).contains(action) {
      let err = AXUIElementPerformAction(e, action as CFString)
      // cannotComplete also means « still running it »: a press that opens a
      // native menu or a modal dialog answers only once that closes.
      if err == .success || err == .cannotComplete { return ["done": true, "late": err != .success] }
      throw axFailure(err, "\(action)")
    }
    if !((req["climb"] as? Bool) ?? false) { break }
    guard let parent = asElement(copyAttr(e, kAXParentAttribute).0) else { break }
    let role = stringAttr(parent, kAXRoleAttribute) ?? ""
    if role == "AXWebArea" || role == "AXWindow" || role == "AXApplication" { break }
    e = parent
  }
  return ["done": false]
}

func focus(_ req: Request) throws -> Any {
  let (_, e) = try element(req)
  let err = AXUIElementSetAttributeValue(e, kAXFocusedAttribute as CFString, kCFBooleanTrue)
  guard err == .success else { throw axFailure(err, "focusing the element") }
  // The page moves its focus a moment after the call returns, and a busy or
  // background one reports it late: over 0.3 s under load. Asked twice, in case
  // the page moved the focus elsewhere in between.
  for i in 0..<100 {
    if (copyAttr(e, kAXFocusedAttribute).0 as? Bool) == true { return ["focused": true] }
    if i == 40 { AXUIElementSetAttributeValue(e, kAXFocusedAttribute as CFString, kCFBooleanTrue) }
    usleep(15_000)
  }
  return ["focused": false]
}

func setValue(_ req: Request) throws -> Any {
  let (_, e) = try element(req)
  let err = AXUIElementSetAttributeValue(e, kAXValueAttribute as CFString, try stringArg(req, "text") as CFString)
  guard err == .success else { throw axFailure(err, "setting the value") }
  return [:] as Request
}

// fieldNow is the field an element designates now. An app may replace a field
// while it is typed into (T3 Code's folder prompt does on the first key): the
// element is then dead, and the text goes on in the focused field of the same
// role and label. Anything else is not that field.
//
// The window's tree is searched: a background app does not say which of its
// elements has the focus (AXFocusedUIElement is empty), the element does.
func fieldNow(_ req: Request, _ e: AXUIElement) -> AXUIElement? {
  if !(stringAttr(e, kAXRoleAttribute) ?? "").isEmpty { return e }
  guard let label = req["label"] as? String, !label.isEmpty, let role = req["role"] as? String,
        let (_, window) = try? targetWindow(req) else { return nil }
  var stack = [window]
  for _ in 0..<6000 {
    guard let x = stack.popLast() else { return nil }
    if stringAttr(x, kAXRoleAttribute) == role, (copyAttr(x, kAXFocusedAttribute).0 as? Bool) == true,
       [kAXTitleAttribute, kAXDescriptionAttribute, kAXPlaceholderValueAttribute].contains(where: { stringAttr(x, $0) == label }) { return x }
    stack.append(contentsOf: copyAttr(x, kAXChildrenAttribute).0 as? [AXUIElement] ?? [])
  }
  return nil
}

// readValue gives a field's whole text and how much of it is selected.
func readValue(_ req: Request) throws -> Any {
  let (_, old) = try element(req)
  guard let e = fieldNow(req, old) else { throw failure("stale", "the field was removed") }
  let value = copyAttr(e, kAXValueAttribute).0
  var selected = CFRange()
  if let r = axValue(copyAttr(e, kAXSelectedTextRangeAttribute).0, .cfRange) { AXValueGetValue(r, .cfRange, &selected) }
  return ["el": number(e), "value": (value as? String) ?? (value as? NSAttributedString)?.string ?? "", "selected": selected.length]
}

// caret selects the whole text (all) or puts the caret at its end.
func caret(_ req: Request) throws -> Any {
  let (_, e) = try element(req)
  let length = (copyAttr(e, kAXNumberOfCharactersAttribute).0 as? NSNumber)?.intValue
    ?? (stringAttr(e, kAXValueAttribute) ?? "").utf16.count
  let all = (req["all"] as? Bool) ?? false
  var range = all ? CFRange(location: 0, length: length) : CFRange(location: length, length: 0)
  guard let value = AXValueCreate(.cfRange, &range) else { throw failure("internal", "cannot create a text range") }
  let err = AXUIElementSetAttributeValue(e, kAXSelectedTextRangeAttribute as CFString, value)
  guard err == .success else { throw axFailure(err, "moving the caret") }
  return ["length": length]
}

func reveal(_ req: Request) throws -> Any {
  let (_, e) = try element(req)
  let err = AXUIElementPerformAction(e, "AXScrollToVisible" as CFString)
  guard err == .success else { throw axFailure(err, "scrolling to the element") }
  return [:] as Request
}

// MARK: - Pointer

// AppKit ignores mouse events posted to a process, so pointer input goes
// through the global event stream: it moves the real pointer (put back after)
// and lands on whatever window is on top. Each action therefore first checks
// that this window belongs to the target app, and refuses otherwise rather
// than click in another application.
func requireUncovered(_ pid: pid_t, _ p: CGPoint) throws {
  let list = CGWindowListCopyWindowInfo([.optionOnScreenOnly], kCGNullWindowID) as? [Request] ?? []
  for w in list {
    guard let b = w[kCGWindowBounds as String] as? Request, let r = CGRect(dictionaryRepresentation: b as CFDictionary), r.contains(p) else { continue }
    if let alpha = (w[kCGWindowAlpha as String] as? NSNumber)?.doubleValue, alpha <= 0 { continue }
    let owner = (w[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value ?? 0
    if owner == pid { return }
    throw failure("covered", "a window of \(w[kCGWindowOwnerName as String] as? String ?? "another application") covers that point, and pointer input would land there")
  }
  throw failure("covered", "that point is not on screen (window minimised, or on another Space)")
}

func flags(_ mods: [String]) -> CGEventFlags {
  var f: CGEventFlags = []
  for m in mods {
    switch m {
    case "Meta": f.insert(.maskCommand)
    case "Control": f.insert(.maskControl)
    case "Alt": f.insert(.maskAlternate)
    case "Shift": f.insert(.maskShift)
    default: break
    }
  }
  return f
}

func mouse(_ type: CGEventType, _ p: CGPoint, _ button: CGMouseButton, _ f: CGEventFlags, _ clicks: Int = 0) throws {
  guard let source = CGEventSource(stateID: .hidSystemState),
        let e = CGEvent(mouseEventSource: source, mouseType: type, mouseCursorPosition: p, mouseButton: button) else {
    throw failure("internal", "cannot create a mouse event")
  }
  e.flags = f
  if clicks > 0 { e.setIntegerValueField(.mouseEventClickState, value: Int64(clicks)) }
  e.post(tap: .cghidEventTap)
  usleep(15_000)
}

func pointArg(_ req: Request, _ x: String = "x", _ y: String = "y") throws -> CGPoint {
  CGPoint(x: try doubleArg(req, x), y: try doubleArg(req, y))
}

func withPointer(_ body: () throws -> Void) rethrows {
  let saved = CGEvent(source: nil)?.location
  defer { if let saved { CGWarpMouseCursorPosition(saved) } }
  try body()
}

func click(_ req: Request) throws -> Any {
  let (pid, _) = try targetWindow(req)
  let p = try pointArg(req)
  try requireUncovered(pid, p)
  let f = flags(req["mods"] as? [String] ?? [])
  let (button, down, up): (CGMouseButton, CGEventType, CGEventType)
  switch req["button"] as? String ?? "left" {
  case "right": (button, down, up) = (.right, .rightMouseDown, .rightMouseUp)
  case "middle": (button, down, up) = (.center, .otherMouseDown, .otherMouseUp)
  default: (button, down, up) = (.left, .leftMouseDown, .leftMouseUp)
  }
  try withPointer {
    try mouse(.mouseMoved, p, button, f)
    for i in 1...max(1, min(try intArg(req, "count", 1), 3)) {
      try mouse(down, p, button, f, i)
      try mouse(up, p, button, f, i)
    }
  }
  return [:] as Request
}

// hover leaves the pointer in place: moving it back would end the hover.
func hover(_ req: Request) throws -> Any {
  let (pid, _) = try targetWindow(req)
  let p = try pointArg(req)
  try requireUncovered(pid, p)
  try mouse(.mouseMoved, CGPoint(x: p.x - 2, y: p.y - 1), .left, [])
  try mouse(.mouseMoved, p, .left, [])
  return [:] as Request
}

func drag(_ req: Request) throws -> Any {
  let (pid, _) = try targetWindow(req)
  let from = try pointArg(req), to = try pointArg(req, "tx", "ty")
  try requireUncovered(pid, from)
  try requireUncovered(pid, to)
  let steps = max(2, min(try intArg(req, "steps", 10), 200))
  try withPointer {
    try mouse(.mouseMoved, from, .left, [])
    try mouse(.leftMouseDown, from, .left, [], 1)
    for i in 1...steps {
      let t = CGFloat(i) / CGFloat(steps)
      try mouse(.leftMouseDragged, CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t), .left, [], 1)
    }
    usleep(60_000)
    try mouse(.leftMouseUp, to, .left, [], 1)
  }
  return [:] as Request
}

func wheel(_ req: Request) throws -> Any {
  let (pid, _) = try targetWindow(req)
  let p = try pointArg(req)
  try requireUncovered(pid, p)
  let dx = try doubleArg(req, "dx", 0), dy = try doubleArg(req, "dy", 0)
  // Large deltas are split: some apps clamp one event's delta.
  let steps = max(try intArg(req, "steps", 1), Int((max(abs(dx), abs(dy)) / 200).rounded(.up)), 1)
  let pause = useconds_t(max(0, min(try intArg(req, "interval_ms", 16), 1000)) * 1000)
  try withPointer {
    CGWarpMouseCursorPosition(p) // a wheel event goes to the window under the pointer
    for i in 0..<steps {
      guard let source = CGEventSource(stateID: .hidSystemState),
            let e = CGEvent(scrollWheelEvent2Source: source, units: .pixel, wheelCount: 2,
                            wheel1: Int32((-dy / Double(steps)).rounded()), wheel2: Int32((-dx / Double(steps)).rounded()), wheel3: 0) else {
        throw failure("internal", "cannot create a wheel event")
      }
      e.location = p
      e.post(tap: .cghidEventTap)
      if i < steps - 1 { usleep(pause) }
    }
    usleep(40_000)
  }
  return [:] as Request
}

// MARK: - Keyboard

// Keyboard events are posted to the process: they reach its main window
// without activating the app, and never another application.

// keyboardWindow makes the target the main window of its app. An app in the
// background drops posted keys while it has none (measured on Electron 45: a
// window opened without focus ignored them all); this neither raises the
// window nor activates the app.
func keyboardWindow(_ req: Request) throws -> pid_t {
  let (pid, w) = try targetWindow(req)
  if (copyAttr(w, kAXMainAttribute).0 as? Bool) != true {
    let err = AXUIElementSetAttributeValue(w, kAXMainAttribute as CFString, kCFBooleanTrue)
    guard err == .success else { throw axFailure(err, "giving the keyboard to the window") }
    usleep(120_000)
  }
  return pid
}

var layoutKeys: [Character: (CGKeyCode, Bool)]?

// keyFor finds the key producing c on the current layout, so cmd+k carries
// the keycode apps match on (TIS is main-thread only, as is this helper).
func keyFor(_ c: Character) -> (CGKeyCode, Bool)? {
  if layoutKeys == nil {
    var map: [Character: (CGKeyCode, Bool)] = [:]
    if let source = TISCopyCurrentKeyboardLayoutInputSource()?.takeRetainedValue(),
       let raw = TISGetInputSourceProperty(source, kTISPropertyUnicodeKeyLayoutData) {
      let data = Unmanaged<CFData>.fromOpaque(raw).takeUnretainedValue() as Data
      data.withUnsafeBytes { buf in
        guard let layout = buf.baseAddress?.assumingMemoryBound(to: UCKeyboardLayout.self) else { return }
        for shift in [false, true] {
          for code in 0..<128 where !(65...92).contains(code) { // not the keypad
            var dead: UInt32 = 0
            var chars = [UniChar](repeating: 0, count: 4)
            var length = 0
            let status = UCKeyTranslate(layout, UInt16(code), UInt16(kUCKeyActionDown), shift ? UInt32(shiftKey >> 8) & 0xff : 0,
                                        UInt32(LMGetKbdType()), OptionBits(kUCKeyTranslateNoDeadKeysBit), &dead, chars.count, &length, &chars)
            guard status == noErr, length == 1 else { continue }
            let ch = Character(String(utf16CodeUnits: chars, count: length))
            if map[ch] == nil { map[ch] = (CGKeyCode(code), shift) }
          }
        }
      }
    }
    layoutKeys = map
  }
  return layoutKeys?[c]
}

func postKey(_ pid: pid_t, _ code: CGKeyCode, _ f: CGEventFlags, _ text: String?, pause: useconds_t = 6_000) throws {
  guard let source = CGEventSource(stateID: .privateState),
        let down = CGEvent(keyboardEventSource: source, virtualKey: code, keyDown: true),
        let up = CGEvent(keyboardEventSource: source, virtualKey: code, keyDown: false) else {
    throw failure("internal", "cannot create keyboard events")
  }
  for e in [down, up] {
    e.flags = f
    if let text {
      let units = Array(text.utf16)
      e.keyboardSetUnicodeString(stringLength: units.count, unicodeString: units)
    }
    e.postToPid(pid)
    usleep(pause)
  }
}

func key(_ req: Request) throws -> Any {
  let pid = try keyboardWindow(req)
  var f = flags(req["mods"] as? [String] ?? [])
  if let c = (req["code"] as? NSNumber)?.intValue {
    // Real keyboards set these on arrows and function keys, and text views
    // ignore an arrow without them.
    if (123...126).contains(c) { f.insert([.maskNumericPad, .maskSecondaryFn]) }
    if [115, 116, 117, 119, 121].contains(c) || (96...111).contains(c) || [118, 120, 122].contains(c) { f.insert(.maskSecondaryFn) }
    try postKey(pid, CGKeyCode(c), f, nil)
    return [:] as Request
  }
  let s = try stringArg(req, "char")
  guard s.count == 1, let c = s.first else { throw failure("bad_request", "char must be one character") }
  guard let (code, shift) = keyFor(c) else {
    try postKey(pid, 0, f, s)
    return [:] as Request
  }
  if shift { f.insert(.maskShift) }
  try postKey(pid, code, f, f.contains(.maskCommand) || f.contains(.maskControl) ? nil : s)
  return [:] as Request
}

// typeText types into the element el, which must hold the focus throughout:
// keystrokes landing elsewhere could trigger the app's shortcuts. A line break
// is Shift+Enter, never Enter, which sends the message in a chat composer.
func typeText(_ req: Request) throws -> Any {
  let pid = try keyboardWindow(req)
  var target = try (req["el"] as? NSNumber).map { _ in try element(req).1 }
  let text = try stringArg(req, "text").replacingOccurrences(of: "\r\n", with: "\n")
  // Always one key per character, as a keyboard does. An event can hold 20 of
  // them, but the composer of T3 Code (ProseMirror) swallows such runs.
  for (i, c) in text.enumerated() {
    if i % 16 == 0, let field = target {
      var held = false
      for _ in 0..<50 where !held { // the page may report the focus late
        if let now = fieldNow(req, field), (copyAttr(now, kAXFocusedAttribute).0 as? Bool) == true {
          target = now
          held = true
        } else {
          usleep(20_000)
        }
      }
      guard held else { throw failure("focus_lost", "the field lost the focus after \(i) of \(text.count) characters") }
    }
    if c == "\n" || c == "\r" {
      try postKey(pid, 36, .maskShift, nil, pause: 1_000)
    } else if c != "\t", let (code, shift) = keyFor(c) {
      try postKey(pid, code, shift ? .maskShift : [], String(c), pause: 1_000)
    } else {
      try postKey(pid, 0, [], String(c), pause: 1_000)
    }
  }
  return [:] as Request
}

// MARK: - Applications

func apps(_ req: Request) throws -> Any {
  NSWorkspace.shared.runningApplications.filter { $0.activationPolicy != .prohibited }.map { app -> Request in
    ["pid": Int(app.processIdentifier), "name": app.localizedName ?? "", "bundle_id": app.bundleIdentifier ?? "",
     "path": app.bundleURL?.path ?? app.executableURL?.path ?? "", "regular": app.activationPolicy == .regular]
  }
}

func trusted(_ req: Request) throws -> Any {
  ["accessibility": AXIsProcessTrusted(), "screen_recording": CGPreflightScreenCaptureAccess()]
}

// expose asks Electron and Chromium for the tree of their pages, which they
// only build for assistive technologies. AXManualAccessibility is Electron's
// documented switch; AXEnhancedUserInterface is avoided, it changes how the
// app's windows move. off undoes it when the session detaches.
func expose(_ req: Request) throws -> Any {
  try requireTrusted()
  let on = (req["on"] as? Bool) ?? true
  let err = AXUIElementSetAttributeValue(appElement(try pidArg(req)), "AXManualAccessibility" as CFString, on ? kCFBooleanTrue : kCFBooleanFalse)
  return ["set": err == .success]
}

// MARK: - Loop

let handlers: [String: (Request) throws -> Any] = [
  "trusted": trusted, "apps": apps, "expose": expose, "windows": windows, "snapshot": snapshot,
  "press": press, "focus": focus, "set_value": setValue, "read_value": readValue, "caret": caret, "reveal": reveal,
  "click": click, "hover": hover, "drag": drag, "wheel": wheel, "key": key, "type_text": typeText,
]

func handle(_ line: String) {
  guard let data = line.data(using: .utf8), let req = (try? JSONSerialization.jsonObject(with: data)) as? Request else {
    send(["id": 0, "ok": false, "error": ["code": "bad_request", "message": "the request is not a JSON object"]])
    return
  }
  let id = req["id"] ?? 0
  do {
    guard let h = handlers[req["cmd"] as? String ?? ""] else { throw failure("bad_request", "unknown command") }
    send(["id": id, "ok": true, "result": try h(req)])
  } catch let f as Failure {
    send(["id": id, "ok": false, "error": ["code": f.code, "message": f.message]])
  } catch {
    send(["id": id, "ok": false, "error": ["code": "internal", "message": "\(error)"]])
  }
}

AXUIElementSetMessagingTimeout(AXUIElementCreateSystemWide(), messagingTimeout)
signal(SIGPIPE, SIG_IGN)
let reader = Thread {
  while let line = readLine(strippingNewline: true) {
    if !line.isEmpty { DispatchQueue.main.async { handle(line) } }
  }
  DispatchQueue.main.async { exit(0) }
}
reader.start()
RunLoop.main.run()
