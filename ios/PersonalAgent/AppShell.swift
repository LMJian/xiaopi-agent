import Identity
import SwiftUI

struct MainAppTabs: View {
    @ObservedObject var chat: ConversationStore
    @ObservedObject var probe: CapabilityProbe
    let identity: IdentityStore
    let account: IdentitySnapshot
    let logout: () -> Void
    let deleteAccount: () -> Void
    @State private var tab = 0

    var body: some View {
        TabView(selection: $tab) {
            NavigationStack {
                ChatHome(chat: chat, identity: identity,
                         didChangeTasks: { Task { await probe.deviceRules.activate() } })
            }
            .tabItem { Label("对话", systemImage: "bubble.left.and.bubble.right") }.tag(0)
            NavigationStack {
                TasksHome(identity: identity, chat: chat, account: account.userID,
                          didChangeTasks: { Task { await probe.deviceRules.activate() } })
            }
            .tabItem { Label("任务", systemImage: "checkmark.square") }.tag(1)
            NavigationStack { SuggestionsHome(identity: identity, chat: chat) }
                .tabItem { Label("建议", systemImage: "sparkles") }.tag(2)
            NavigationStack {
                ProfileHome(identity: identity, probe: probe, chat: chat, account: account,
                            logout: logout, deleteAccount: deleteAccount)
            }
            .tabItem { Label("我的", systemImage: "person.crop.circle") }.tag(3)
        }
        .environmentObject(probe.deviceRules)
        .tint(.primary)
        .sheet(item: $probe.notificationTarget) { target in
            NavigationStack {
                Group {
                    switch target {
                    case .message(let message):
                        NotificationConversation(store: chat, identity: identity, target: message)
                    case .approval(let reminder):
                        ApprovalFollowupView(reminder: reminder, identity: identity, inbox: chat.calendarInbox,
                                             didChangeTasks: { Task { await probe.deviceRules.activate() } })
                    }
                }
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { probe.notificationTarget = nil } } }
            }
            .environmentObject(probe.deviceRules)
        }
    }
}

struct ProfileHome: View {
    let identity: IdentityStore
    @ObservedObject var probe: CapabilityProbe
    @ObservedObject var chat: ConversationStore
    let account: IdentitySnapshot
    let logout: () -> Void
    let deleteAccount: () -> Void
    @State private var confirmLogout = false

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 21) {
                PageHeading(title: "更懂你的习惯", subtitle: "偏好、权限与连接，都由你掌握。")
                AppCard {
                    NavigationLink { MemoryPanel(identity: identity, chat: chat) } label: {
                        FeatureLabel(title: "小皮记住的事", subtitle: "确认、纠正或删除你的偏好", symbol: "brain")
                    }
                    Divider()
                    NavigationLink { GrantsPanel(identity: identity) } label: {
                        FeatureLabel(title: "隐私与授权", subtitle: "查看允许读取的范围", symbol: "hand.raised")
                    }
                }
                Text("设备能力").font(.headline)
                AppCard {
                    NavigationLink { DeviceRulePanel(deviceRules: probe.deviceRules) } label: {
                        FeatureLabel(title: "健康与定位", subtitle: "步数、家附近位置与监听状态", symbol: "heart")
                    }
                    Divider()
                    NavigationLink { NotificationSettings(probe: probe, chat: chat, identity: identity, account: account.userID) } label: {
                        FeatureLabel(title: "日历与通知", subtitle: "原设备执行与结果送达", symbol: "bell")
                    }
                }
                Text("账号与服务").font(.headline)
                AppCard {
                    NavigationLink { serviceSettings } label: {
                        FeatureLabel(title: "账号与连接", subtitle: "服务地址、退出与数据管理", symbol: "person.crop.circle")
                    }
                    Divider()
                    NavigationLink { diagnostics } label: {
                        FeatureLabel(title: "帮助与诊断", subtitle: "同步信息与端侧能力测试", symbol: "questionmark.circle")
                    }
                }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("我的")
        .navigationBarTitleDisplayMode(.inline)
    }

    private var serviceSettings: some View {
        Form {
            Section("当前连接") {
                Text(identity.address).textSelection(.enabled)
                Text("切换服务时，请先退出，再使用新的服务地址登录。")
                    .font(.footnote).foregroundStyle(.secondary)
            }
            Section("Apple 账号") {
                AppleAccountStatus(identity: identity)
            }
            Section("账号") {
                Button("退出登录") { confirmLogout = true }
                Button("删除账号与数据", role: .destructive, action: deleteAccount)
            }
        }
        .navigationTitle("账号与连接")
        .confirmationDialog("退出当前账号？", isPresented: $confirmLogout) {
            Button("退出登录", role: .destructive, action: logout)
        } message: { Text("断网时会先停止使用本地身份，恢复网络后继续同步撤销。") }
    }

    private var diagnostics: some View {
        Form {
            Section("同步与身份") {
                LabeledContent("账号", value: account.userID.uuidString).textSelection(.enabled)
                if let device = account.deviceID {
                    LabeledContent("原设备", value: device.uuidString).textSelection(.enabled)
                }
                Button("重新同步对话") { Task { await chat.flush(); await chat.refreshList() } }
                if let error = chat.error { Text(error).foregroundStyle(.secondary) }
            }
            Section {
                NavigationLink("端侧能力测试") { CapabilityView(probe: probe) }
            } footer: {
                Text("测试页面可检查健康、定位、日历和通知能力，并导出脱敏记录。")
            }
        }
        .navigationTitle("帮助与诊断")
    }
}

private struct NotificationSettings: View {
    @ObservedObject var probe: CapabilityProbe
    @ObservedObject var chat: ConversationStore
    let identity: IdentityStore
    let account: UUID
    @State private var actions = false

    var body: some View {
        Form {
            Section("日历") {
                Button("查看审批与原设备操作") { actions = true }
                Text("写入前会核对操作参数，并在原 iPhone 前台获取系统权限。")
                    .font(.footnote).foregroundStyle(.secondary)
            }
            Section("结果通知") {
                LabeledContent("App 通知设置", value: probe.businessNotifications ? "已开启" : "已关闭")
                Button(probe.businessNotifications ? "关闭结果通知" : "开启结果通知") {
                    Task {
                        if probe.businessNotifications { await probe.disableResultNotifications() }
                        else { await probe.registerPush() }
                    }
                }
                Text("审批中的「1 分钟后提醒我」只在这台 iPhone 上提醒，沿用主动建议里的静默时段，不会开启结果推送。关闭结果通知会同时清除已安排的审批提醒。")
                    .font(.footnote).foregroundStyle(.secondary)
            }
        }
        .navigationTitle("日历与通知")
        .sheet(isPresented: $actions) { ActionCenter(chat: chat, didChangeTasks: { Task { await probe.deviceRules.activate() } }) }
    }
}
