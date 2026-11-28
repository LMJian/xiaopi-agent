import Foundation
import XCTest
@testable import Identity

private final class TestVault: Vault {
    var value: StoredIdentity?
    func read() throws -> StoredIdentity? { value }
    func write(_ value: StoredIdentity) throws { self.value = value }
    func clear() throws { value = nil }
}

final class IdentityTests: XCTestCase {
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
        let email = try XCTUnwrap(params["M0_G02_EMAIL"])
        let password = try XCTUnwrap(params["M0_G02_PASSWORD"])
        let namespace = "m0-test-" + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: namespace))
        defer { defaults.removePersistentDomain(forName: namespace) }
        let vault = TestVault()
        let first = IdentityStore(vault: vault, defaults: defaults)
        try await first.login(address: address, email: email, password: password)
        let original = try XCTUnwrap(vault.value)
        let device = try XCTUnwrap(original.device)
        XCTAssertEqual(first.snapshot?.deviceID, device.deviceId)
        XCTAssertNil(defaults.object(forKey: "access_token"))
        XCTAssertFalse(String(decoding: try JSONEncoder().encode(original), as: UTF8.self).contains(password))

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

        try await logoutRestore.login(address: address, email: email, password: password)
        let next = try XCTUnwrap(vault.value)
        XCTAssertEqual(next.installationID, original.installationID)
        XCTAssertNotEqual(next.signingKey, original.signingKey)
        try await logoutRestore.logout()
        XCTAssertNil(vault.value)
    }
}
