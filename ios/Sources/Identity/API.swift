import Foundation

public struct AppleAuthorization: Codable, Sendable {
    public let identityToken: String
    public let authorizationCode: String

    public init(identityToken: String, authorizationCode: String) {
        self.identityToken = identityToken
        self.authorizationCode = authorizationCode
    }
}

struct AppleLoginChallenge: Decodable {
    let challengeToken: String
    let nonce: String
    let expiresAtMs: Int64
}

public struct AccountProfile: Decodable, Sendable {
    public let userId: UUID
    public let appleUserId: String?
    public let email: String?
}

public struct Session: Codable, Sendable {
    public let accessToken: String
    public let userId: UUID
    public let expiresAtMs: Int64
}

public struct DeviceCredential: Codable, Sendable {
    public let deviceId: UUID
    public let registrationVersion: Int64
    public let deviceToken: String
    public let expiresAtMs: Int64
}

struct Challenge: Decodable {
    let challengeId: UUID
    let signingPayload: String
    let expiresAtMs: Int64
}

struct DeviceStatus: Decodable {
    let deviceId: UUID
    let registrationVersion: Int64
    let active: Bool
}

public enum IdentityError: Error {
    case address, response, proof, storage(OSStatus), busy
    case server(status: Int, requestID: String?)

    public var status: Int? {
        if case .server(let status, _) = self { return status }
        return nil
    }
    public var requestID: String? {
        if case .server(_, let requestID) = self { return requestID }
        return nil
    }
}

public struct Endpoint: Codable, Equatable, Sendable {
    let url: URL

    public init(_ input: String) throws {
        guard let parts = URLComponents(string: input.trimmingCharacters(in: .whitespacesAndNewlines)),
              let host = parts.host, !host.isEmpty, parts.user == nil, parts.password == nil,
              parts.query == nil, parts.fragment == nil, ["", "/"].contains(parts.path),
              let url = parts.url else { throw IdentityError.address }
        var allowed = parts.scheme == "https"
        #if DEBUG
        allowed = allowed || (parts.scheme == "http" && ["127.0.0.1", "localhost"].contains(host))
        #endif
        guard allowed else { throw IdentityError.address }
        self.url = url
    }

    public var address: String { url.absoluteString }
}

final class RejectRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

struct API {
    let endpoint: Endpoint
    private static let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.httpShouldSetCookies = false
        config.urlCache = nil
        config.timeoutIntervalForRequest = 12
        config.timeoutIntervalForResource = 20
        return URLSession(configuration: config, delegate: RejectRedirects(), delegateQueue: nil)
    }()

    func request<T: Decodable>(_ method: String, _ path: String, token: String? = nil,
                               body: [String: String]? = nil, requestID: UUID = UUID()) async throws -> T {
        let data = try await send(method, path, token: token, body: body, requestID: requestID)
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(T.self, from: data)
    }

    func send(_ method: String, _ path: String, token: String? = nil,
              body: [String: String]? = nil, requestID: UUID = UUID()) async throws -> Data {
        let encoded = try body.map { try JSONSerialization.data(withJSONObject: $0) }
        return try await sendData(method, path, token: token, payload: encoded, requestID: requestID)
    }

    func sendData(_ method: String, _ path: String, token: String?, payload: Data?, requestID: UUID,
                  responseLimit: Int = 65_536) async throws -> Data {
        let pieces = path.split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)
        guard let relativePath = pieces.first, relativePath.hasPrefix("v1/") || relativePath == "readyz",
              !relativePath.split(separator: "/").contains(".."),
              var components = URLComponents(url: endpoint.url.appendingPathComponent(String(relativePath)),
                                             resolvingAgainstBaseURL: false) else {
            throw IdentityError.address
        }
        if pieces.count == 2 { components.percentEncodedQuery = String(pieces[1]) }
        guard let url = components.url else { throw IdentityError.address }
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.setValue(requestID.uuidString.lowercased(), forHTTPHeaderField: "X-Request-ID")
        request.setValue(path.contains("/events") && method == "GET" ? "text/event-stream" : "application/json",
                         forHTTPHeaderField: "Accept")
        if let token { request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization") }
        if let payload {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = payload
        }
        let (bytes, response) = try await Self.session.bytes(for: request)
        guard let http = response as? HTTPURLResponse else { throw IdentityError.response }
        guard (200..<300).contains(http.statusCode) else {
            let serverID = http.value(forHTTPHeaderField: "X-Request-ID")
            throw IdentityError.server(status: http.statusCode, requestID: serverID ?? requestID.uuidString)
        }
        var data = Data()
        for try await byte in bytes {
            guard data.count < responseLimit else { throw IdentityError.response }
            data.append(byte)
        }
        return data
    }
}
