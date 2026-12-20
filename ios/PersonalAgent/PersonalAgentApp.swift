import AuthenticationServices
import Identity
import SwiftUI

@main
struct PersonalAgentApp: App {
    init() { _ = MemoryExportFiles.shared }
    @UIApplicationDelegateAdaptor(CapabilityProbe.self) private var probe
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            AccountView(probe: probe)
                #if UI_TESTING
                .preferredColorScheme(ProcessInfo.processInfo.arguments.contains("--ui-test-dark") ? .dark : .light)
                #endif
                .onChange(of: scenePhase, initial: true) { _, phase in
                    probe.recordPhase(phase)
                }
        }
    }
}

struct AccountView: View {
    @ObservedObject var probe: CapabilityProbe
    @Environment(\.scenePhase) private var scenePhase
    private var identity: IdentityStore { probe.identity }
    @State private var account: IdentitySnapshot?
    @State private var chatStore: ConversationStore?
    @State private var address = ""
    @State private var appleFlow = AppleAuthorizationFlow()
    @State private var error: String?
    @State private var loading = false
    @State private var restoring = true
    @State private var signingOut = false
    @State private var logoutPending = false
    @State private var confirmAccountDelete = false
    @State private var confirmDisconnect = false
    @State private var storedSession = false

    var body: some View {
        Group {
            if signingOut {
                ProgressView("正在退出登录")
            } else if let account, let chatStore {
                MainAppTabs(chat: chatStore, probe: probe, identity: identity, account: account,
                            syncingAccount: loading, logout: signOut, deleteAccount: { confirmAccountDelete = true })
            } else {
                NavigationStack { loginPage }
            }
        }
        .confirmationDialog("删除个人账号与服务端数据？", isPresented: $confirmAccountDelete) {
            Button("删除账号", role: .destructive) {
                run {
                    try? MemoryExportFiles.shared.purgeAll()
                    try await identity.deleteAccount()
                    probe.deviceRules.deactivate()
                    probe.stopNotifications()
                }
            }
            .disabled(loading)
        } message: { Text("系统日历里已写入的日程会保留。") }
        .alert("断开旧服务连接？", isPresented: $confirmDisconnect) {
            Button("清除本机登录并继续", role: .destructive, action: disconnectOldService)
                .disabled(loading || restoring)
            Button("取消", role: .cancel) {}
        } message: {
            Text("继续会清除此设备保存的旧登录，并停止退出重试。旧服务上的设备授权可能仍有效。")
        }
        .alert("暂时无法完成操作", isPresented: Binding(get: { account != nil && error != nil }, set: { if !$0 { error = nil } })) {
            Button("知道了") { error = nil }
        } message: { Text(error ?? "") }
        .task {
            address = identity.address
            run { try await restoreIdentity() }
        }
        .onReceive(NotificationCenter.default.publisher(for: ASAuthorizationAppleIDProvider.credentialRevokedNotification)) { _ in
            if account != nil || identity.hasStoredSession { signOut() }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active && !restoring && !loading && (storedSession || logoutPending) {
                run { try await restoreIdentity() }
            }
        }
    }

    private var loginPage: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 24) {
                Image(systemName: "sparkles")
                    .font(.system(size: 40, weight: .light))
                    .foregroundStyle(.blue)
                    .padding(.top, 32)
                    .accessibilityHidden(true)
                PageHeading(title: "你好，我是小皮", subtitle: "你的事，我帮你跟进。")
                if restoring || loading {
                    ProgressView(restoring ? "正在恢复身份" : "正在同步")
                        .frame(maxWidth: .infinity).padding()
                }
                if logoutPending {
                    InlineNotice(text: "已停止使用本地身份，等待服务端确认退出。")
                    Button("重试同步") { run { try await restoreIdentity() } }
                        .buttonStyle(.borderedProminent)
                    Button("连接其他服务") { confirmDisconnect = true }
                        .buttonStyle(.bordered)
                        .disabled(loading || restoring)
                        .accessibilityIdentifier("login.disconnect")
                } else if storedSession {
                    InlineNotice(text: "本地身份正在等待确认，请重试同步或退出。")
                    Button("重试同步") { run { try await restoreIdentity() } }
                    Button("退出登录", action: signOut)
                } else if !restoring {
                    AppCard {
                        Text("连接你的助理").font(.headline)
                        TextField("服务地址（HTTPS）", text: $address)
                            .keyboardType(.URL).textContentType(.URL)
                            .textInputAutocapitalization(.never).autocorrectionDisabled()
                            .accessibilityIdentifier("login.address")
                    }
                    AppleContinueButton {
                        run { try await identity.login(address: address, authorize: appleFlow.authorize) }
                    }
                    .frame(height: 52)
                    .disabled(loading || restoring || address.isEmpty)
                    Text("首次通过 Apple 继续会自动创建账号。登录凭证保存在此设备的 Keychain 中。")
                        .font(.footnote).foregroundStyle(AppStyle.secondaryText)
                }
                if let error { InlineNotice(text: error, symbol: "exclamationmark.circle") }
                NavigationLink("端侧能力测试") { CapabilityView(probe: probe) }
                    .font(.footnote)
            }
            .padding(24)
        }
        .background(AppStyle.background)
        .navigationBarTitleDisplayMode(.inline)
    }

    private func restoreIdentity() async throws {
        try await identity.restore()
        guard !signingOut, identity.snapshot != nil else { return }
        let profile = try await identity.accountProfile()
        guard !signingOut else { return }
        if try await !appleFlow.isAuthorized(userID: profile.appleUserId) { signOut() }
    }

    private func signOut() {
        guard !signingOut else { return }
        signingOut = true
        try? MemoryExportFiles.shared.purgeAll()
        probe.deviceRules.deactivate()
        probe.stopNotifications()
        // If a foreground check is in flight, it will sign out before publishing its result.
        if !loading { run() }
    }

    private func disconnectOldService() {
        run {
            probe.deviceRules.deactivate()
            probe.stopNotifications()
            try identity.disconnectPendingLogout()
            try? MemoryExportFiles.shared.purgeAll()
        }
    }

    private func run(_ operation: @escaping @MainActor () async throws -> Void = {}) {
        guard !loading else { return }
        loading = true
        error = nil
        Task {
            do {
                try await operation()
                if !identity.address.isEmpty { address = identity.address }
            } catch let error as ASAuthorizationError where error.code == .canceled {
                self.error = nil
            } catch {
                self.error = display(error)
            }
            if signingOut {
                do {
                    try await identity.logout()
                    error = nil
                } catch {
                    self.error = display(error)
                }
                signingOut = false
            }
            let current = identity.snapshot
            if current?.userID != account?.userID { try? MemoryExportFiles.shared.purgeAll() }
            if current?.userID != account?.userID || chatStore == nil {
                chatStore = current.map { ConversationStore(identity: identity, account: $0.userID) }
            }
            account = current
            probe.bindNotifications()
            logoutPending = identity.revocationPending
            storedSession = identity.hasStoredSession
            loading = false
            restoring = false
            // A slow listener sync must not prevent signing out of the account.
            if storedSession { await probe.deviceRules.activate() }
            else { probe.deviceRules.deactivate() }
        }
    }

    private func display(_ error: any Error) -> String {
        switch error {
        case IdentityError.address:
            return "请输入有效的 HTTPS 服务地址。"
        case IdentityError.busy:
            return "本地保存了会话，请先重试同步。"
        case let IdentityError.server(status, requestID):
            let description = status == 401 ? "登录失败或会话已失效。" : "服务暂时无法完成操作（\(status)）。"
            return requestID.map { "\(description) 请求 ID \($0)" } ?? description
        case IdentityError.storage:
            return "暂时无法访问 Keychain。请解锁设备后重试。"
        case is URLError:
            return "无法连接服务。请检查网络、地址和 HTTPS 证书。"
        default:
            return "身份同步失败，请重试。"
        }
    }
}
