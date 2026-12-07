import AuthenticationServices
import Foundation
import Identity
import SwiftUI
import UIKit

struct AppleContinueButton: UIViewRepresentable {
    let action: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(action: action) }

    func makeUIView(context: Context) -> ASAuthorizationAppleIDButton {
        let button = ASAuthorizationAppleIDButton(type: .continue, style: .black)
        button.cornerRadius = 14
        button.accessibilityIdentifier = "login.apple"
        button.addTarget(context.coordinator, action: #selector(Coordinator.handleTap), for: .touchUpInside)
        return button
    }

    func updateUIView(_ uiView: ASAuthorizationAppleIDButton, context: Context) {
        context.coordinator.action = action
    }

    final class Coordinator: NSObject {
        var action: () -> Void
        init(action: @escaping () -> Void) { self.action = action }
        @objc func handleTap() { action() }
    }
}

@MainActor
final class AppleAuthorizationFlow: NSObject, ASAuthorizationControllerDelegate, ASAuthorizationControllerPresentationContextProviding {
    private var continuation: CheckedContinuation<AppleAuthorization, Error>?
    private var controller: ASAuthorizationController?

    func authorize(nonce: String) async throws -> AppleAuthorization {
        #if UI_TESTING
        return try await TestAppleAuthorization.authorize(nonce: nonce)
        #else
        guard continuation == nil else { throw IdentityError.busy }
        let request = ASAuthorizationAppleIDProvider().createRequest()
        request.nonce = nonce
        request.requestedScopes = [.email]
        return try await withCheckedThrowingContinuation { continuation in
            self.continuation = continuation
            let controller = ASAuthorizationController(authorizationRequests: [request])
            controller.delegate = self
            controller.presentationContextProvider = self
            self.controller = controller
            controller.performRequests()
        }
        #endif
    }

    func isAuthorized(userID: String) async throws -> Bool {
        #if UI_TESTING
        return true
        #else
        let state = try await ASAuthorizationAppleIDProvider().credentialState(forUserID: userID)
        return state == .authorized
        #endif
    }

    func presentationAnchor(for controller: ASAuthorizationController) -> ASPresentationAnchor {
        UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
            .flatMap(\.windows).first(where: \.isKeyWindow) ?? ASPresentationAnchor()
    }

    func authorizationController(controller: ASAuthorizationController, didCompleteWithAuthorization authorization: ASAuthorization) {
        guard let credential = authorization.credential as? ASAuthorizationAppleIDCredential,
              let token = credential.identityToken, let code = credential.authorizationCode,
              let identity = String(data: token, encoding: .utf8),
              let authorizationCode = String(data: code, encoding: .utf8) else {
            complete(.failure(IdentityError.response))
            return
        }
        complete(.success(AppleAuthorization(identityToken: identity, authorizationCode: authorizationCode)))
    }

    func authorizationController(controller: ASAuthorizationController, didCompleteWithError error: Error) {
        complete(.failure(error))
    }

    private func complete(_ result: Result<AppleAuthorization, Error>) {
        let pending = continuation
        continuation = nil
        controller = nil
        pending?.resume(with: result)
    }
}

#if UI_TESTING
private enum TestAppleAuthorization {
    @MainActor
    static func authorize(nonce: String) async throws -> AppleAuthorization {
        let env = ProcessInfo.processInfo.environment
        guard let raw = env["UI_APPLE_CONTROL_URL"], let base = URL(string: raw),
              base.scheme == "http", ["127.0.0.1", "localhost"].contains(base.host),
              let subject = env["UI_APPLE_SUBJECT"] else { throw IdentityError.address }
        var request = URLRequest(url: base.appendingPathComponent("apple-authorize"))
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try JSONSerialization.data(withJSONObject: ["nonce": nonce, "subject": subject])
        let (body, response) = try await URLSession.shared.data(for: request)
        if (response as? HTTPURLResponse)?.statusCode == 409 { throw ASAuthorizationError(.canceled) }
        guard (response as? HTTPURLResponse)?.statusCode == 200 else { throw IdentityError.response }
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(AppleAuthorization.self, from: body)
    }
}
#endif

struct AppleAccountStatus: View {
    let identity: IdentityStore
    @State private var profile: AccountProfile?
    @State private var flow = AppleAuthorizationFlow()
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if let profile {
                if profile.appleUserId != nil {
                    Label("已连接 Apple 账号", systemImage: "checkmark.shield")
                    if let email = profile.email { Text(email).font(.footnote).foregroundStyle(.secondary) }
                } else {
                    Text("连接 Apple 账号后，可通过系统授权登录这个小皮账号。")
                        .font(.footnote).foregroundStyle(.secondary)
                    AppleContinueButton { link() }
                        .frame(height: 48).disabled(busy)
                }
            } else if error == nil {
                ProgressView("正在读取账号")
            } else {
                Button("重试读取") { Task { await load() } }
            }
            if let error { Text(error).font(.footnote).foregroundStyle(.red) }
        }
        .task { await load() }
    }

    private func load() async {
        error = nil
        do { profile = try await identity.accountProfile() }
        catch { self.error = "账号信息读取失败，请稍后重试。" }
    }

    private func link() {
        guard !busy else { return }
        busy = true
        error = nil
        Task { @MainActor in
            defer { busy = false }
            do {
                try await identity.linkApple(authorize: flow.authorize)
                await load()
            } catch let error as ASAuthorizationError where error.code == .canceled {
                self.error = nil
            } catch {
                self.error = (error as? IdentityError)?.status == 409
                    ? "该 Apple 账号已有关联，请使用对应的小皮账号。" : "连接失败，请稍后重试。"
            }
        }
    }
}
