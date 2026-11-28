import Foundation
import CryptoKit
import Darwin

struct RunnerError: Error, LocalizedError {
    let code: String
    let message: String
    var errorDescription: String? { message }
    init(_ code: String, _ message: String) { self.code = code; self.message = message }
}

func errorObject(_ error: Error) -> [String: Any] {
    if let e = error as? RunnerError { return ["ok": false, "error": ["code": e.code, "message": e.message]] }
    let ns = error as NSError
    return ["ok": false, "error": ["code": "\(ns.domain):\(ns.code)", "message": ns.localizedDescription]]
}

func jsonData(_ object: [String: Any]) throws -> Data {
    var data = try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes])
    data.append(0x0a)
    return data
}

func emit(_ object: [String: Any], to handle: FileHandle = .standardOutput) {
    if let data = try? jsonData(object) { try? handle.write(contentsOf: data) }
}

func progress(_ phase: String, _ detail: [String: Any] = [:]) {
    var object = detail
    object["phase"] = phase
    object["time"] = ISO8601DateFormatter().string(from: Date())
    emit(object, to: .standardError)
}

func writePrivate(_ data: Data, to url: URL, mode: mode_t = 0o600) throws {
    try data.write(to: url, options: [.atomic])
    guard chmod(url.path, mode) == 0 else { throw RunnerError("file_permissions", "Cannot secure \(url.lastPathComponent)") }
}

func writeJSON(_ value: [String: Any], to url: URL, mode: mode_t = 0o600) throws {
    try writePrivate(jsonData(value), to: url, mode: mode)
}

func object(from data: Data) throws -> [String: Any] {
    guard let value = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
        throw RunnerError("invalid_json", "Expected a JSON object")
    }
    return value
}

func digest(_ data: Data) -> String { SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined() }

struct Arguments {
    let command: String
    var positional: [String] = []
    var values: [String: String] = [:]
    var flags: Set<String> = []
    init(_ raw: [String]) throws {
        command = raw.first ?? "help"
        var i = 1
        while i < raw.count {
            let name = raw[i]
            if !name.hasPrefix("--") { positional.append(name); i += 1; continue }
            if ["--force", "--help", "--recovery"].contains(name) {
                guard flags.insert(name).inserted else { throw RunnerError("argument", "Repeated \(name)") }
                i += 1; continue
            }
            guard i + 1 < raw.count, !raw[i + 1].hasPrefix("--"), values[name] == nil else {
                throw RunnerError("argument", "Missing or repeated value for \(name)")
            }
            values[name] = raw[i + 1]; i += 2
        }
    }
    func string(_ name: String) throws -> String {
        guard let value = values[name], !value.isEmpty else { throw RunnerError("argument", "\(name) is required") }
        return value
    }
    func path(_ name: String) throws -> URL { URL(fileURLWithPath: try string(name)).standardizedFileURL }
    func integer(_ name: String, default fallback: Int) throws -> Int {
        guard let value = values[name] else { return fallback }
        guard let result = Int(value), result > 0 else { throw RunnerError("argument", "\(name) must be a positive integer") }
        return result
    }
    func validate(values allowed: Set<String>, flags allowedFlags: Set<String> = [], positionals: Int = 0) throws {
        guard positional.count == positionals else { throw RunnerError("argument", "Unexpected positional arguments") }
        if let bad = Set(values.keys).subtracting(allowed).first { throw RunnerError("argument", "Unknown argument \(bad)") }
        if let bad = flags.subtracting(allowedFlags).first { throw RunnerError("argument", "Unknown flag \(bad)") }
    }
}

func readLineJSON(fd: Int32, maximum: Int = 65536) throws -> [String: Any] {
    var data = Data()
    var chunk = [UInt8](repeating: 0, count: 4096)
    while data.count < maximum {
        let remaining = min(chunk.count, maximum - data.count)
        let count = chunk.withUnsafeMutableBytes { raw in
            Darwin.read(fd, raw.baseAddress!, remaining)
        }
        if count == 0 { break }
        if count < 0 { if errno == EINTR { continue }; throw RunnerError("socket_read", String(cString: strerror(errno))) }
        let slice = chunk[0..<count]
        if let newline = slice.firstIndex(of: 0x0a) {
            data.append(contentsOf: slice[0..<newline])
            return try object(from: data)
        }
        data.append(contentsOf: slice)
    }
    if data.isEmpty { return [:] }
    guard data.count < maximum else { throw RunnerError("request_too_large", "Request exceeds 64 KiB") }
    return try object(from: data)
}

// barnCLICandidates mirrors Go's runnerCandidates layouts in reverse so the
// desktop app can invoke `barn mac stop` regardless of whether Barn.app sits
// beside barn, inside libexec/, or inside ../libexec/barn-mac/.
func barnCLICandidates(bundleURL: URL) -> [URL] {
    let parent = bundleURL.deletingLastPathComponent()
    let grandParent = parent.deletingLastPathComponent()
    return [
        parent.appendingPathComponent("barn"),
        grandParent.appendingPathComponent("barn"),
        grandParent.appendingPathComponent("bin/barn"),
        grandParent.deletingLastPathComponent().appendingPathComponent("bin/barn"),
    ]
}

// barnHomeForSlot derives BARN_HOME from a canonical <BARN_HOME>/mac/slots/<name>
// slot path, verifying the layout rather than blindly stripping path components.
func barnHomeForSlot(_ slot: URL) -> String? {
    let slotsDir = slot.deletingLastPathComponent()
    let macDir = slotsDir.deletingLastPathComponent()
    guard slotsDir.lastPathComponent == "slots", macDir.lastPathComponent == "mac" else {
        return nil
    }
    return macDir.deletingLastPathComponent().path
}

func sendJSON(_ value: [String: Any], fd: Int32) throws {
    let data = try jsonData(value)
    try data.withUnsafeBytes { raw in
        var written = 0
        while written < raw.count {
            let count = Darwin.write(fd, raw.baseAddress!.advanced(by: written), raw.count - written)
            if count < 0 { if errno == EINTR { continue }; throw RunnerError("socket_write", String(cString: strerror(errno))) }
            written += count
        }
    }
}
