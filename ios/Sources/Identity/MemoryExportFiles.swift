import CryptoKit
import Foundation

public enum MemoryExportFileError: Error { case expired, invalidData }

/// Owns only the app's temporary export directory. Content never enters defaults
/// or the normal conversation cache. A new process removes every residual copy.
@MainActor
public final class MemoryExportFiles {
    public static let shared = MemoryExportFiles()
    private let root: URL
    private var active: (url: URL, scope: String, created: Date, uptime: TimeInterval)?
    private var launchClean = false
    private let lifetime: TimeInterval = 24 * 60 * 60

    public init(root: URL? = nil) {
        self.root = root ?? FileManager.default.temporaryDirectory.appendingPathComponent("XiaopiMemoryExports", isDirectory: true)
        do { try purgeAll() } catch { launchClean = false }
    }

    public func purgeAll() throws {
        active = nil
        if FileManager.default.fileExists(atPath: root.path) { try FileManager.default.removeItem(at: root) }
        launchClean = true
    }

    public func save(_ data: Data, account: UUID, server: String, now: Date = Date(),
                     uptime: TimeInterval = ProcessInfo.processInfo.systemUptime) throws -> URL {
        guard data.count <= 262_144, String(data: data, encoding: .utf8) != nil else { throw MemoryExportFileError.invalidData }
        try purgeAll()
        let scope = accountScope(account, server)
        var directory = root.appendingPathComponent(scope, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try directory.setResourceValues(values)
        #if os(iOS)
        try FileManager.default.setAttributes([.protectionKey: FileProtectionType.complete], ofItemAtPath: directory.path)
        #endif
        var url = directory.appendingPathComponent("xiaopi-memories.md")
        do {
            #if os(iOS)
            try data.write(to: url, options: [.atomic, .completeFileProtection])
            #else
            try data.write(to: url, options: .atomic)
            #endif
            try url.setResourceValues(values)
            active = (url, scope, now, uptime)
            return url
        } catch {
            try? purgeAll()
            throw error
        }
    }

    public func shareable(account: UUID, server: String, now: Date = Date(),
                          uptime: TimeInterval = ProcessInfo.processInfo.systemUptime) throws -> URL {
        guard launchClean, let file = active, file.scope == accountScope(account, server),
              uptime >= file.uptime, uptime - file.uptime < lifetime,
              now.timeIntervalSince(file.created) < lifetime,
              FileManager.default.fileExists(atPath: file.url.path) else {
            try purgeAll()
            throw MemoryExportFileError.expired
        }
        return file.url
    }

    public func removeExpired(account: UUID, server: String) throws {
        guard active != nil else { return }
        _ = try shareable(account: account, server: server)
    }

    private func accountScope(_ account: UUID, _ server: String) -> String {
        SHA256.hash(data: Data((server + account.uuidString).utf8)).map { String(format: "%02x", $0) }.joined()
    }
}
