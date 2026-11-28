import Identity
import SwiftUI

@main
struct PersonalAgentApp: App {
    @UIApplicationDelegateAdaptor(CapabilityProbe.self) private var probe
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            AccountView(probe: probe)
                .onChange(of: scenePhase, initial: true) { _, phase in
                    probe.recordPhase(phase)
                }
        }
    }
}

struct AccountView: View {
    @ObservedObject var probe: CapabilityProbe
    @Environment(\.scenePhase) private var scenePhase
    @State private var identity = IdentityStore()
    @State private var account: IdentitySnapshot?
    @State private var chatStore: ConversationStore?
    @State private var address = ""
    @State private var email = ""
    @State private var password = ""
    @State private var error: String?
    @State private var loading = false
    @State private var restoring = true
    @State private var logoutPending = false
    @State private var confirmAccountDelete = false
    @State private var storedSession = false

    var body: some View {
        NavigationStack {
            Form {
                if let account {
                    Section {
                        if let chatStore {
                            NavigationLink("对话与任务") {
                                BusinessHome(chat: chatStore, identity: identity, didChangeTasks: { Task { await probe.deviceRules.activate() } })
                            }
                        }
                        NavigationLink("记忆") { MemoryPanel(identity: identity) }
                        NavigationLink("主动建议") { TopicPanel(identity: identity) }
                        if probe.businessNotifications {
                            Button("关闭结果通知") { Task { await probe.disableResultNotifications() } }
                        } else {
                            Button("开启结果通知") { Task { await probe.registerPush() } }
                        }
                        NavigationLink("设备监听") { DeviceRulePanel(deviceRules: probe.deviceRules) }
                    }
                    Section("账号与设备") {
                        LabeledContent("账号", value: account.userID.uuidString)
                        if let deviceID = account.deviceID {
                            LabeledContent("设备", value: deviceID.uuidString)
                        }
                        Button("删除账号与数据", role: .destructive) { confirmAccountDelete = true }
                            .disabled(loading)
                        Button("退出登录", role: .destructive) {
                            run {
                                probe.deviceRules.deactivate()
                                probe.stopNotifications()
                                try await identity.logout()
                            }
                        }
                        .disabled(loading)
                    }
                } else if storedSession {
                    Section("账号与设备") {
                        Button("退出登录", role: .destructive) {
                            run {
                                probe.deviceRules.deactivate()
                                probe.stopNotifications()
                                try await identity.logout()
                            }
                        }
                        .disabled(loading)
                    }
                } else if !restoring && !logoutPending {
                    Section("登录") {
                        TextField("服务地址（HTTPS）", text: $address)
                            .keyboardType(.URL)
                            .textContentType(.URL)
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                        TextField("邮箱", text: $email)
                            .keyboardType(.emailAddress)
                            .textContentType(.username)
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                        SecureField("密码", text: $password).textContentType(.password)
                        Button("登录") {
                            let input = password
                            password = ""
                            run { try await identity.login(address: address, email: email, password: input) }
                        }
                        .disabled(loading || address.isEmpty || email.isEmpty || password.isEmpty)
                    }
                }
                if loading {
                    ProgressView()
                }
                if logoutPending {
                    Text("已停止使用本地身份，等待服务端确认退出。")
                }
                if let error {
                    Section {
                        Text(error).foregroundStyle(.red)
                        Button("重试同步") { run { try await identity.restore() } }
                            .disabled(loading)
                    }
                }
                NavigationLink("端侧能力测试") { CapabilityView(probe: probe) }
            }
            .confirmationDialog("删除个人账号与服务端数据？", isPresented: $confirmAccountDelete) {
                Button("删除账号", role: .destructive) {
                    run {
                        try await identity.deleteAccount()
                        probe.deviceRules.deactivate()
                        probe.stopNotifications()
                    }
                }
                Button("取消", role: .cancel) {}
            } message: { Text("系统日历里已写入的日程会保留。") }
            .navigationTitle("小皮")
            .navigationDestination(item: Binding(get: { account != nil ? probe.notificationTarget : nil },
                                                 set: { probe.notificationTarget = $0 })) { target in
                if let chatStore { NotificationConversation(store: chatStore, identity: identity, target: target) }
            }
            .task {
                address = identity.address
                run { try await identity.restore() }
            }
            .onChange(of: scenePhase) { _, phase in
                if phase == .active && !restoring && (storedSession || logoutPending) {
                    run { try await identity.restore() }
                }
            }
        }
    }

    private func run(_ operation: @escaping @MainActor () async throws -> Void) {
        guard !loading else { return }
        loading = true
        error = nil
        Task {
            do {
                try await operation()
            } catch {
                self.error = display(error)
            }
            let current = identity.snapshot
            if current?.userID != account?.userID || chatStore == nil {
                chatStore = current.map { ConversationStore(identity: identity, account: $0.userID) }
            }
            account = current
            probe.bindNotifications(identity)
            if account != nil { await probe.deviceRules.activate() }
            logoutPending = identity.revocationPending
            storedSession = identity.hasStoredSession
            if !identity.address.isEmpty { address = identity.address }
            loading = false
            restoring = false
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
