import Foundation
import XCTest
@testable import Identity

final class MemoryExportFilesTests: XCTestCase {
    @MainActor
    func testExportFilesAccountExpiryAndClockRollback() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let files = MemoryExportFiles(root: root)
        let account = UUID()
        let server = "https://example.invalid"
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let file = try files.save(Data("# Synthetic\n".utf8), account: account, server: server, now: now, uptime: 100)
        XCTAssertEqual(try files.shareable(account: account, server: server, now: now, uptime: 101), file)
        XCTAssertTrue(try file.resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup == true)
        // A backwards wall clock cannot extend the monotonic 24-hour boundary.
        XCTAssertEqual(try files.shareable(account: account, server: server, now: now.addingTimeInterval(-500), uptime: 86_499), file)
        XCTAssertThrowsError(try files.shareable(account: account, server: server, now: now.addingTimeInterval(-500), uptime: 86_500))
        XCTAssertFalse(FileManager.default.fileExists(atPath: file.path))
        _ = try files.save(Data("Synthetic".utf8), account: account, server: server, now: now, uptime: 100)
        XCTAssertThrowsError(try files.shareable(account: UUID(), server: server, now: now, uptime: 101))
        XCTAssertFalse(FileManager.default.fileExists(atPath: root.path))
        _ = try files.save(Data("Synthetic".utf8), account: account, server: server, now: now, uptime: 100)
        XCTAssertThrowsError(try files.shareable(account: account, server: "https://other.invalid", now: now, uptime: 101))
        _ = try files.save(Data("Synthetic".utf8), account: account, server: server, now: now, uptime: 100)
        XCTAssertThrowsError(try files.shareable(account: account, server: server, now: now.addingTimeInterval(86_400), uptime: 101))
    }
    @MainActor
    func testExportFilesRestartCompletionAndByteLimit() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let account = UUID()
        let files = MemoryExportFiles(root: root)
        let first = try files.save(Data(repeating: 65, count: 262_144), account: account, server: "https://example.invalid")
        XCTAssertTrue(FileManager.default.fileExists(atPath: first.path))
        XCTAssertThrowsError(try files.save(Data(repeating: 65, count: 262_145), account: account, server: "https://example.invalid"))
        let restarted = MemoryExportFiles(root: root)
        XCTAssertFalse(FileManager.default.fileExists(atPath: first.path))
        let second = try restarted.save(Data("Synthetic".utf8), account: account, server: "https://example.invalid")
        try restarted.purgeAll()
        XCTAssertFalse(FileManager.default.fileExists(atPath: second.path))
        XCTAssertThrowsError(try restarted.shareable(account: account, server: "https://example.invalid"))
        XCTAssertThrowsError(try restarted.save(Data([0xff]), account: account, server: "https://example.invalid"))
    }
}
