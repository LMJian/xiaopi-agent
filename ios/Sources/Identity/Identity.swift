import CryptoKit
import Foundation
import Security

public struct IdentitySnapshot: Sendable {
    public let userID: UUID
    public let deviceID: UUID?
}

struct StoredIdentity: Codable {
    let endpoint: Endpoint
    let installationID: UUID
    let session: Session
    let signingKey: Data
    var device: DeviceCredential?
    var pendingLogout: UUID?
}

protocol Vault {
    func read() throws -> StoredIdentity?
    func write(_ value: StoredIdentity) throws
    func clear() throws
}

struct KeychainVault: Vault {
    let service: String
    var query: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: service, kSecAttrAccount as String: "identity-v1"]
    }

    func read() throws -> StoredIdentity? {
        var request = query
        request[kSecReturnData as String] = true
        request[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else { throw IdentityError.storage(status) }
        return try JSONDecoder().decode(StoredIdentity.self, from: data)
    }

    func write(_ value: StoredIdentity) throws {
        let data = try JSONEncoder().encode(value)
        let fields = [kSecValueData as String: data]
        let status = SecItemUpdate(query as CFDictionary, fields as CFDictionary)
        if status == errSecItemNotFound {
            var entry = query
            entry[kSecValueData as String] = data
            entry[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            let added = SecItemAdd(entry as CFDictionary, nil)
            guard added == errSecSuccess else { throw IdentityError.storage(added) }
        } else if status != errSecSuccess {
            throw IdentityError.storage(status)
        }
    }

    func clear() throws {
        let status = SecItemDelete(query as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw IdentityError.storage(status) }
    }
}

@MainActor
public final class IdentityStore {
    public static let defaultAddress = "https://43.143.59.152"
    private let vault: Vault
    private let defaults: UserDefaults
    private var busy = false
    private var restoration: Task<Void, Error>?
    public private(set) var snapshot: IdentitySnapshot?
    public private(set) var revocationPending = false
    public private(set) var hasStoredSession = false

    public convenience init(namespace: String = "app.personalagent.identity") {
        self.init(vault: KeychainVault(service: namespace), defaults: .standard)
    }

    init(vault: Vault, defaults: UserDefaults) {
        self.vault = vault
        self.defaults = defaults
    }

    public var operationInProgress: Bool { busy }

    public var address: String { defaults.string(forKey: "server-address") ?? Self.defaultAddress }

    public func localProductDirectory(_ account: UUID) -> URL {
        let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        let scope = SHA256.hash(data: Data((address + account.uuidString).utf8))
        return support.appendingPathComponent("PersonalAgent")
            .appendingPathComponent(scope.map { String(format: "%02x", $0) }.joined())
    }

    public func cachedDeviceForLocalRules() throws -> IdentitySnapshot? {
        guard let identity = try vault.read(), identity.pendingLogout == nil, let device = identity.device,
              identity.session.expiresAtMs > Int64(Date().timeIntervalSince1970 * 1000) else { return nil }
        return IdentitySnapshot(userID: identity.session.userId, deviceID: device.deviceId)
    }

    public func productRequest(_ method: String, _ path: String, payload: Data? = nil,
                               device: Bool = false, requestID: UUID = UUID()) async throws -> Data {
        guard !busy || restoration != nil, var identity = try vault.read(), identity.pendingLogout == nil,
              identity.session.expiresAtMs > Int64(Date().timeIntervalSince1970 * 1000) else {
            throw IdentityError.server(status: 401, requestID: nil)
        }
        // Background events may arrive long after the last foreground verification.
        // Renew before sending, never by replaying a request with side effects.
        if restoration != nil || (device && identity.device.map(needsRenewal) == true) {
            try await restore()
            guard !busy, let current = try vault.read(), current.pendingLogout == nil,
                  current.session.accessToken == identity.session.accessToken else {
                throw IdentityError.server(status: 401, requestID: nil)
            }
            identity = current
        }
        let token: String
        if device {
            guard let credential = identity.device,
                  credential.expiresAtMs > Int64(Date().timeIntervalSince1970 * 1000) else {
                throw IdentityError.server(status: 401, requestID: nil)
            }
            token = credential.deviceToken
        } else {
            token = identity.session.accessToken
        }
        let result = try await API(endpoint: identity.endpoint).sendData(
            method, path, token: token, payload: payload, requestID: requestID, responseLimit: 1_048_576)
        guard let current = try vault.read(), current.pendingLogout == nil,
              current.session.accessToken == identity.session.accessToken else {
            throw IdentityError.server(status: 401, requestID: nil)
        }
        return result
    }

    private var installationID: UUID {
        if let raw = defaults.string(forKey: "installation-id"), let saved = UUID(uuidString: raw) { return saved }
        let id = UUID()
        defaults.set(id.uuidString, forKey: "installation-id")
        return id
    }

    private func lock() throws {
        guard !busy else { throw IdentityError.busy }
        busy = true
    }

    public func login(address: String, authorize: @MainActor (String) async throws -> AppleAuthorization) async throws {
        try lock()
        defer { busy = false }
        guard try vault.read() == nil else { throw IdentityError.busy }
        let endpoint = try Endpoint(address)
        let api = API(endpoint: endpoint)
        let challenge: AppleLoginChallenge = try await api.request(
            "POST", "v1/auth/apple/challenges")
        let authorization = try await authorize(challenge.nonce)
        let session: Session = try await api.request("POST", "v1/auth/apple/sessions", body: [
            "challenge_token": challenge.challengeToken, "identity_token": authorization.identityToken,
            "authorization_code": authorization.authorizationCode])
        let identity = StoredIdentity(endpoint: endpoint, installationID: installationID, session: session,
                                      signingKey: Curve25519.Signing.PrivateKey().rawRepresentation)
        try vault.write(identity)
        hasStoredSession = true
        defaults.set(endpoint.address, forKey: "server-address")
        try await resume(identity)
    }

    public func accountProfile() async throws -> AccountProfile {
        let body = try await productRequest("GET", "v1/account")
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(AccountProfile.self, from: body)
    }

    public func restore() async throws {
        if let restoration { return try await restoration.value }
        try lock()
        // All foreground and background callers join the same token rotation.
        let task = Task {
            defer { busy = false; restoration = nil }
            try await restoreStoredSession()
        }
        restoration = task
        try await task.value
    }

    private func restoreStoredSession() async throws {
        guard let identity = try vault.read() else {
            snapshot = nil
            revocationPending = false
            hasStoredSession = false
            return
        }
        hasStoredSession = identity.pendingLogout == nil
        if let requestID = identity.pendingLogout {
            snapshot = nil
            revocationPending = true
            try await revoke(identity, requestID: requestID)
        } else {
            try await resume(identity)
        }
    }

    public func logout() async throws {
        await cancelRestoration()
        try lock()
        defer { busy = false }
        guard var identity = try vault.read() else {
            snapshot = nil
            hasStoredSession = false
            return
        }
        let requestID = identity.pendingLogout ?? UUID()
        identity.pendingLogout = requestID
        identity.device = nil
        try vault.write(identity)
        snapshot = nil
        hasStoredSession = false
        try? FileManager.default.removeItem(at: localProductDirectory(identity.session.userId))
        revocationPending = true
        try await revoke(identity, requestID: requestID)
    }

    public func disconnectPendingLogout() throws {
        try lock()
        defer { busy = false }
        guard let identity = try vault.read(), identity.pendingLogout != nil else {
            throw IdentityError.busy
        }
        let directory = localProductDirectory(identity.session.userId)
        try clearStoredSession()
        snapshot = nil
        revocationPending = false
        defaults.removeObject(forKey: "server-address")
        try? FileManager.default.removeItem(at: directory)
    }

    public func deleteAccount() async throws {
        await cancelRestoration()
        try lock()
        defer { busy = false }
        guard let identity = try vault.read(), identity.pendingLogout == nil else { return }
        _ = try await API(endpoint: identity.endpoint).send("DELETE", "v1/account", token: identity.session.accessToken)
        snapshot = nil
        try? FileManager.default.removeItem(at: localProductDirectory(identity.session.userId))
        try clearStoredSession()
    }

    private func revoke(_ identity: StoredIdentity, requestID: UUID) async throws {
        do {
            _ = try await API(endpoint: identity.endpoint).send("DELETE", "v1/auth/sessions/current",
                                                                token: identity.session.accessToken, requestID: requestID)
        } catch let error as IdentityError where error.status == 401 {
            // An expired session cannot call logout, and G02 device renewal is independent.
            // Keep the local key fenced and clear the unusable credentials.
        }
        try clearStoredSession()
        revocationPending = false
    }

    private func cancelRestoration() async {
        guard let restoration else { return }
        restoration.cancel()
        try? await restoration.value
    }

    private func clearStoredSession() throws {
        snapshot = nil
        try vault.clear()
        hasStoredSession = false
    }

    private func needsRenewal(_ device: DeviceCredential) -> Bool {
        device.expiresAtMs <= Int64((Date().timeIntervalSince1970 + 30) * 1000)
    }

    private func resume(_ stored: StoredIdentity) async throws {
        guard Double(stored.session.expiresAtMs) / 1000 > Date().timeIntervalSince1970 else {
            try clearStoredSession()
            return
        }
        var identity = stored
        let api = API(endpoint: identity.endpoint)
        let key = try Curve25519.Signing.PrivateKey(rawRepresentation: identity.signingKey)
        let device: DeviceCredential
        if let old = identity.device {
            let path = "v1/devices/" + old.deviceId.uuidString.lowercased()
            do {
                let status: DeviceStatus = try await api.request("GET", path, token: identity.session.accessToken)
                guard status.active, status.deviceId == old.deviceId,
                      status.registrationVersion == old.registrationVersion else {
                    try clearStoredSession()
                    return
                }
                if !needsRenewal(old) {
                    device = old
                } else {
                    let challenge: Challenge = try await api.request("POST", path + "/token-challenges")
                    device = try await api.request("POST", path + "/tokens", body: try proof(challenge, identity, key))
                    guard device.deviceId == old.deviceId, device.registrationVersion == old.registrationVersion else {
                        throw IdentityError.proof
                    }
                }
            } catch let error as IdentityError where error.status == 401 || error.status == 404 {
                try clearStoredSession()
                throw error
            }
        } else {
            do {
                let challenge: Challenge = try await api.request(
                    "POST", "v1/devices/challenges", token: identity.session.accessToken,
                    body: ["installation_id": identity.installationID.uuidString.lowercased(),
                           "public_key": key.publicKey.rawRepresentation.base64EncodedString()])
                device = try await api.request("POST", "v1/devices", token: identity.session.accessToken,
                                               body: try proof(challenge, identity, key))
            } catch let error as IdentityError where error.status == 401 {
                try clearStoredSession()
                throw error
            }
        }
        if identity.device?.deviceToken != device.deviceToken {
            identity.device = device
            try vault.write(identity)
        }
        snapshot = IdentitySnapshot(userID: identity.session.userId, deviceID: device.deviceId)
    }

    private func proof(_ challenge: Challenge, _ identity: StoredIdentity,
                       _ key: Curve25519.Signing.PrivateKey) throws -> [String: String] {
        let parts = challenge.signingPayload.split(separator: "\n", omittingEmptySubsequences: false)
        guard parts.count == 7, parts[0] == "personal-agent/device/v1",
              UUID(uuidString: String(parts[1])) == challenge.challengeId,
              UUID(uuidString: String(parts[2])) == identity.session.userId,
              UUID(uuidString: String(parts[3])) == identity.installationID,
              parts[4] == key.publicKey.rawRepresentation.base64EncodedString(),
              parts[5].count == 43,
              Int64(parts[6]) == challenge.expiresAtMs / 1000,
              Double(challenge.expiresAtMs) / 1000 > Date().timeIntervalSince1970 else {
            throw IdentityError.proof
        }
        let signature = try key.signature(for: Data(challenge.signingPayload.utf8))
        return ["challenge_id": challenge.challengeId.uuidString.lowercased(), "signature": signature.base64EncodedString()]
    }
}
