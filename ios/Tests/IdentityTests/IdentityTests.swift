import Foundation
import XCTest
@testable import Identity

private final class TestVault: Vault {
    var value: StoredIdentity?
    var clearError: Error?
    func read() throws -> StoredIdentity? { value }
    func write(_ value: StoredIdentity) throws { self.value = value }
    func clear() throws {
        if let clearError { throw clearError }
        value = nil
    }
}

final class IdentityTests: XCTestCase {
    @MainActor
    func testDefaultCloudAddressAndExplicitOverride() throws {
        let namespace = "m0-default-" + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: namespace))
        defer { defaults.removePersistentDomain(forName: namespace) }
        let store = IdentityStore(vault: TestVault(), defaults: defaults)

        XCTAssertEqual(store.address, "https://43.143.59.152")
        XCTAssertNoThrow(try Endpoint(store.address))

        defaults.set("https://selfhosted.example.invalid:8443", forKey: "server-address")
        XCTAssertEqual(store.address, "https://selfhosted.example.invalid:8443")
        XCTAssertNoThrow(try Endpoint(store.address))
    }

    @MainActor
    func testDisconnectPendingLogoutRetainsFenceOnStorageFailure() async throws {
        let namespace = "m0-disconnect-" + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: namespace))
        defer { defaults.removePersistentDomain(forName: namespace) }
        let vault = TestVault()
        let installation = UUID()
        let oldAddress = "http://127.0.0.1:1"
        defaults.set(oldAddress, forKey: "server-address")
        defaults.set(installation.uuidString, forKey: "installation-id")
        vault.value = StoredIdentity(endpoint: try Endpoint(oldAddress), installationID: installation,
                                     session: Session(accessToken: "synthetic-old-token", userId: UUID(),
                                                      expiresAtMs: Int64.max),
                                     signingKey: Data(repeating: 1, count: 32), pendingLogout: UUID())
        let store = IdentityStore(vault: vault, defaults: defaults)
        let pending = vault.value?.pendingLogout
        let directory = store.localProductDirectory(try XCTUnwrap(vault.value?.session.userId))
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        do {
            try await store.restore()
            XCTFail("unreachable old service must leave logout pending")
        } catch is URLError {}
        XCTAssertTrue(store.revocationPending)
        do {
            try await store.login(address: oldAddress) { _ in throw IdentityError.proof }
            XCTFail("pending logout must fence new login")
        } catch IdentityError.busy {}

        vault.clearError = IdentityError.storage(-50)
        XCTAssertThrowsError(try store.disconnectPendingLogout())
        XCTAssertEqual(vault.value?.pendingLogout, pending)
        XCTAssertEqual(store.address, oldAddress)
        XCTAssertTrue(store.revocationPending)
        XCTAssertTrue(FileManager.default.fileExists(atPath: directory.path))

        vault.clearError = nil
        try store.disconnectPendingLogout()
        XCTAssertNil(vault.value)
        XCTAssertNil(store.snapshot)
        XCTAssertFalse(store.revocationPending)
        XCTAssertFalse(store.hasStoredSession)
        XCTAssertEqual(store.address, IdentityStore.defaultAddress)
        XCTAssertEqual(defaults.string(forKey: "installation-id"), installation.uuidString)
        XCTAssertFalse(FileManager.default.fileExists(atPath: directory.path))
    }

    @MainActor
    func testDisconnectDoesNotClearActiveIdentity() throws {
        let namespace = "m0-active-" + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: namespace))
        defer { defaults.removePersistentDomain(forName: namespace) }
        let vault = TestVault()
        let store = IdentityStore(vault: vault, defaults: defaults)
        XCTAssertThrowsError(try store.disconnectPendingLogout())
        vault.value = StoredIdentity(endpoint: try Endpoint("https://example.invalid"), installationID: UUID(),
                                     session: Session(accessToken: "synthetic", userId: UUID(), expiresAtMs: Int64.max),
                                     signingKey: Data(repeating: 1, count: 32))
        XCTAssertThrowsError(try store.disconnectPendingLogout())
        XCTAssertNotNil(vault.value)
    }

    @MainActor
    func testRealG02LoginAfterDisconnectingOldService() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let address = env["M0_G02_URL"] else { throw XCTSkip("Run scripts/check-m0-ios.py for real G02") }
        let namespace = "m0-new-service-" + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: namespace))
        defer { defaults.removePersistentDomain(forName: namespace) }
        let vault = TestVault()
        let installation = UUID()
        defaults.set(installation.uuidString, forKey: "installation-id")
        let oldKey = Data(repeating: 2, count: 32)
        vault.value = StoredIdentity(endpoint: try Endpoint("https://old.example.invalid"), installationID: installation,
                                     session: Session(accessToken: "synthetic-old", userId: UUID(), expiresAtMs: Int64.max),
                                     signingKey: oldKey, pendingLogout: UUID())
        let store = IdentityStore(vault: vault, defaults: defaults)
        try store.disconnectPendingLogout()
        try await store.login(address: address, authorize: authorize)
        let current = try XCTUnwrap(vault.value)
        XCTAssertEqual(current.installationID, installation)
        XCTAssertEqual(current.endpoint.address, address)
        XCTAssertNotEqual(current.signingKey, oldKey)
        XCTAssertNotEqual(current.session.accessToken, "synthetic-old")
        XCTAssertNotNil(store.snapshot?.deviceID)
        try await store.logout()
        XCTAssertNil(vault.value)
    }

    func testEndpointSecurity() throws {
        XCTAssertNoThrow(try Endpoint("https://example.invalid:8443"))
        for unsafe in ["http://example.invalid", "https://user:secret@example.invalid",
                       "https://example.invalid?user=foo", "https://example.invalid/other"] {
            XCTAssertThrowsError(try Endpoint(unsafe))
        }
        #if !DEBUG
        XCTAssertThrowsError(try Endpoint("http://127.0.0.1:8080"))
        #endif
    }

    @MainActor
    func testRealG02LoginRestoreRenewAndRevoke() async throws {
        let params = ProcessInfo.processInfo.environment
        guard let address = params["M0_G02_URL"] else { throw XCTSkip("Run scripts/check-m0-ios.py for real G02") }
        let namespace = "m0-test-" + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: namespace))
        defer { defaults.removePersistentDomain(forName: namespace) }
        let vault = TestVault()
        let first = IdentityStore(vault: vault, defaults: defaults)
        try await first.login(address: address, authorize: authorize)
        let original = try XCTUnwrap(vault.value)
        let device = try XCTUnwrap(original.device)
        XCTAssertEqual(first.snapshot?.deviceID, device.deviceId)
        XCTAssertNil(defaults.object(forKey: "access_token"))
        XCTAssertFalse(String(decoding: try JSONEncoder().encode(original), as: UTF8.self).contains("identity_token"))
        let profile = try await first.accountProfile()
        XCTAssertEqual(profile.userId, original.session.userId)
        XCTAssertNotNil(profile.appleUserId)
        try await first.linkApple(authorize: authorize)
        XCTAssertEqual(first.snapshot?.userID, original.session.userId)

        let reopened = IdentityStore(vault: vault, defaults: defaults)
        try await reopened.restore()
        XCTAssertEqual(first.snapshot?.userID, reopened.snapshot?.userID)
        XCTAssertEqual(reopened.snapshot?.deviceID, device.deviceId)

        var expired = original
        expired.device = DeviceCredential(deviceId: device.deviceId, registrationVersion: device.registrationVersion,
                                          deviceToken: device.deviceToken, expiresAtMs: 1)
        try vault.write(expired)
        try await reopened.restore()
        let renewed = try XCTUnwrap(vault.value?.device)
        XCTAssertEqual(renewed.deviceId, device.deviceId)
        XCTAssertEqual(renewed.registrationVersion, device.registrationVersion)
        XCTAssertNotEqual(renewed.deviceToken, device.deviceToken)
        let api = API(endpoint: original.endpoint)
        let devicePath = "v1/devices/" + device.deviceId.uuidString.lowercased()

        do {
            let _: DeviceStatus = try await api.request("GET", devicePath, token: device.deviceToken)
            XCTFail("old device token must be revoked after renewal")
        } catch let error as IdentityError {
            XCTAssertEqual(error.status, 401)
            XCTAssertNotNil(error.requestID)
        }

        // Resume a persisted offline logout on fresh process state. This must not reactivate the device.
        var pending = try XCTUnwrap(vault.value)
        pending.pendingLogout = UUID()
        pending.device = nil
        try vault.write(pending)
        let logoutRestore = IdentityStore(vault: vault, defaults: defaults)
        try await logoutRestore.restore()
        XCTAssertNil(logoutRestore.snapshot)
        XCTAssertFalse(logoutRestore.revocationPending)
        XCTAssertNil(vault.value)

        for token in [renewed.deviceToken, original.session.accessToken] {
            do {
                let _: DeviceStatus = try await api.request("GET", devicePath, token: token)
                XCTFail("revoked token was accepted")
            } catch let error as IdentityError {
                XCTAssertEqual(error.status, 401)
            }
        }

        try await logoutRestore.login(address: address, authorize: authorize)
        let next = try XCTUnwrap(vault.value)
        XCTAssertEqual(next.installationID, original.installationID)
        XCTAssertNotEqual(next.signingKey, original.signingKey)
        try await logoutRestore.logout()
        XCTAssertNil(vault.value)
    }
    @MainActor
    private func authorize(nonce: String) async throws -> AppleAuthorization {
        let env = ProcessInfo.processInfo.environment
        let raw = try XCTUnwrap(env["M0_APPLE_CONTROL_URL"])
        let base = try XCTUnwrap(URL(string: raw))
        var request = URLRequest(url: base.appendingPathComponent("apple-authorize"))
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try JSONSerialization.data(withJSONObject: ["nonce": nonce,
            "subject": try XCTUnwrap(env["M0_APPLE_SUBJECT"])])
        let (body, response) = try await URLSession.shared.data(for: request)
        XCTAssertEqual((response as? HTTPURLResponse)?.statusCode, 200)
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(AppleAuthorization.self, from: body)
    }

}
