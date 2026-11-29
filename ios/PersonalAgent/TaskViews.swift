import Foundation
import Identity
import SwiftUI

extension ProductTask {
    var title: String { instruction ?? (goalKind == "action" ? "日历安排" : kind == "proactive_topic" ? "任务回顾" : "条件提醒") }
    var ended: Bool { lifecycleState != "open" || intentState == "canceled" }
    var statusText: String {
        if disputed == true { return "执行结果有争议，待核对" }
        if operationState == "unknown" { return "日历结果待核对" }
        if publicationState == "failed" && operationState == "succeeded" { return "已执行，回复待同步" }
        if operationState == "failed" { return "日历操作失败" }
        if lifecycleState == "completed" { return "已完成" }
        if lifecycleState == "expired" { return "已过期" }
        if intentState == "paused" { return "已暂停" }
        if intentState == "canceled" { return "已取消" }
        if listenerState == "device_inactive" { return "原 iPhone 当前不可用" }
        if listenerState == "blocked" { return "需要检查权限或监听" }
        if listenerState == "pending_config" { return "正在同步到原 iPhone" }
        return kind == "event" ? "等待条件满足" : "等待处理"
    }
    var canRetryCompute: Bool {
        kind == "event" && goalKind == "notify" && intentState == "active" && !ended &&
            latestOccurrenceState == "failed" && (latestOccurrenceDeadlineMs ?? 0) > Int64(Date().timeIntervalSince1970 * 1000)
    }
}

@MainActor
private final class TaskListStore: ObservableObject {
    @Published var items: [ProductTask] = []
    @Published var error: String?
    @Published var loading = false
    @Published var cursor: String?
    let identity: IdentityStore

    init(identity: IdentityStore) { self.identity = identity }

    func load(more: Bool = false) async {
        guard !loading, !more || cursor != nil else { return }
        loading = true
        defer { loading = false }
        do {
            let suffix = more ? cursor.map { "?cursor=" + $0 } ?? "" : ""
            let data = try await identity.productRequest("GET", "v1/tasks" + suffix)
            let page = try productDecode(TaskPage.self, from: data)
            if more {
                let known = Set(items.map(\.id))
                items.append(contentsOf: page.items.filter { !known.contains($0.id) })
            } else { items = page.items }
            cursor = page.nextCursor
            error = nil
        } catch { self.error = productErrorText(error) }
    }
}

struct TasksHome: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    let didChangeTasks: () -> Void
    @StateObject private var store: TaskListStore
    @State private var filter = "active"
    @State private var create = false
    @State private var actions = false
    @Environment(\.scenePhase) private var scene

    init(identity: IdentityStore, chat: ConversationStore, account: UUID, didChangeTasks: @escaping () -> Void) {
        self.identity = identity
        self.chat = chat
        self.account = account
        self.didChangeTasks = didChangeTasks
        _store = StateObject(wrappedValue: TaskListStore(identity: identity))
    }

    private var visible: [ProductTask] {
        store.items.filter { task in
            if filter == "ended" { return task.ended }
            if filter == "paused" { return !task.ended && task.intentState == "paused" }
            return !task.ended && task.intentState == "active"
        }
    }

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "帮你跟进", subtitle: "想做的事，都有清楚的下一步。")
                Button { actions = true } label: {
                    AppCard { FeatureLabel(title: "待处理事项", subtitle: "审批、原设备执行与结果核对", symbol: "checkmark.bubble") }
                }.buttonStyle(.plain)
                Picker("任务状态", selection: $filter) {
                    Text("进行中").tag("active")
                    Text("已暂停").tag("paused")
                    Text("已结束").tag("ended")
                }.pickerStyle(.segmented)
                if store.loading && store.items.isEmpty { ProgressView().frame(maxWidth: .infinity).padding() }
                ForEach(visible) { task in
                    NavigationLink {
                        TaskDetail(task: task, identity: identity, chat: chat, account: account) {
                            Task { await store.load(); didChangeTasks() }
                        }
                    } label: {
                        AppCard {
                            Text(task.title).font(.headline).foregroundStyle(.primary).lineLimit(2)
                            if let rule = task.rule {
                                Text(rule.descriptionText).font(.subheadline).foregroundStyle(.secondary).lineLimit(2)
                            }
                            StatusPill(text: task.statusText, symbol: task.ended ? "checkmark.circle" : "clock")
                        }
                    }.buttonStyle(.plain)
                }
                if visible.isEmpty && !store.loading {
                    AppEmptyState(title: filter == "active" ? "这里等着你的下一件事" : "这类任务暂时为空",
                                  explanation: "创建提醒后，小皮会在这里跟进状态。", symbol: "checkmark.square")
                }
                if store.cursor != nil { Button("加载更多任务") { Task { await store.load(more: true) } } }
                if let error = store.error { InlineNotice(text: error) }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("任务").navigationBarTitleDisplayMode(.inline)
        .toolbar { Button { create = true } label: { Image(systemName: "plus") }.accessibilityLabel("创建条件提醒") }
        .sheet(isPresented: $create) {
            TaskCreationFlow(identity: identity, chat: chat) {
                Task { await store.load(); didChangeTasks() }
            }
        }
        .sheet(isPresented: $actions) { ActionCenter(identity: identity, account: account, chat: chat, didChangeTasks: didChangeTasks) }
        .task(id: scene) { if scene == .active { await store.load() } }
        .refreshable { await store.load() }
    }
}

extension WatchRule {
    var descriptionText: String {
        conditions.map { leaf in
            if leaf.kind == "health.daily_steps", let value = leaf.value { return "当天达到 \(value) 步" }
            if leaf.kind == "location.entered" && leaf.placeRef == "home" { return "进入家附近" }
            return "条件暂不可识别"
        }.joined(separator: "，且")
    }
}

private struct TaskCreationFlow: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let didSave: () -> Void
    @State private var conversation: UUID?
    @State private var creating = false
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        Group {
            if let conversation {
                EventTaskForm(identity: identity, conversation: conversation, didSave: didSave)
            } else {
                NavigationStack {
                    List {
                        Section {
                            Text("提醒结果会发送到你选择的对话。")
                                .foregroundStyle(.secondary)
                            Button("为提醒新建对话") {
                                guard !creating else { return }
                                creating = true
                                Task { conversation = await chat.create(); creating = false }
                            }
                            .disabled(creating)
                        }
                        Section("选择已有对话") {
                            ForEach(chat.list) { item in
                                Button(item.title ?? "新对话") { conversation = item.id }
                            }
                            if chat.hasMoreConversations { Button("加载更多") { Task { await chat.loadMoreConversations() } } }
                        }
                        if let error = chat.error { Text(error).foregroundStyle(.secondary) }
                    }
                    .navigationTitle("提醒发到哪里")
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } } }
                    .task { await chat.refreshList() }
                }
            }
        }
    }
}

private struct TaskRunInfo: Decodable {
    let state: String
    let reason: String?
}

struct TaskDetail: View {
    @State var task: ProductTask
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    let didChange: () -> Void
    @State private var run: TaskRunInfo?
    @State private var error: String?
    @State private var busy = false
    @State private var editing = false
    @State private var actions = false
    @State private var confirmCancel = false
    @State private var retry: String?

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                PageHeading(title: task.title, subtitle: task.kind == "event" ? "有效期内满足约定条件后提醒一次。" : "查看这件事的实际进展。")
                StatusPill(text: task.statusText)
                if let rule = task.rule {
                    AppCard {
                        Text("提醒条件").font(.headline)
                        Text(rule.descriptionText)
                        LabeledContent("时区", value: rule.window.timeZone).font(.subheadline)
                    }
                }
                AppCard {
                    Text("有效期与设备").font(.headline)
                    LabeledContent("截止", value: date(task.expiresAtMs))
                    LabeledContent("允许迟到", value: "\(task.maxDelayMs / 60000) 分钟")
                    if let device = task.originDeviceId {
                        LabeledContent("执行设备", value: device == identity.snapshot?.deviceID ? "当前 iPhone" : "原 iPhone")
                    }
                    if let created = task.createdAtMs { LabeledContent("创建于", value: date(created)) }
                }.font(.subheadline)
                if task.kind == "proactive_topic" {
                    NavigationLink { TopicPanel(identity: identity) } label: {
                        AppCard { FeatureLabel(title: "任务回顾设置", subtitle: "授权、频率与静默时段", symbol: "sparkles") }
                    }.buttonStyle(.plain)
                } else if !task.ended {
                    AppCard {
                        Text("管理任务").font(.headline)
                        if task.kind == "event" { Button("编辑提醒") { editing = true } }
                        Button(task.intentState == "paused" ? "恢复任务" : "暂停任务") {
                            Task { await command(task.intentState == "paused" ? "resume" : "pause") }
                        }
                        Button("取消任务", role: .destructive) { confirmCancel = true }
                    }
                }
                AppCard {
                    Text("最近执行与结果").font(.headline)
                    if let occurrence = task.latestOccurrenceState {
                        LabeledContent("执行", value: ["claimed":"已接收", "running":"执行中", "succeeded":"已完成", "failed":"失败", "canceled":"已取消"][occurrence] ?? occurrence)
                    } else { Text("尚无执行记录").foregroundStyle(.secondary) }
                    if let run {
                        LabeledContent("运行", value: ["queued":"已排队", "running":"正在处理", "waiting_approval":"等你确认", "waiting_device":"等待原设备", "waiting_result":"等待设备结果", "retry_wait":"等待恢复", "succeeded":"处理完成", "failed":"未完成", "canceled":"已取消"][run.state] ?? "状态待确认")
                        if let reason = run.reason, !reason.isEmpty { Text("运行说明 · " + reason).font(.footnote).foregroundStyle(.secondary) }
                    }
                    if let publication = task.publicationState {
                        LabeledContent("消息", value: ["pending":"等待发布", "committed":"已发布", "failed":"发布失败", "suppressed":"已停止发布"][publication] ?? publication)
                    }
                    if task.publicationState == "failed" && task.operationState != "unknown" && task.disputed != true {
                        Button("重试发布结果") { retry = "publish" }
                    }
                    if task.canRetryCompute { Button("重新执行失败的提醒") { retry = "compute" } }
                    if task.operationId != nil || task.operationState != nil {
                        Button("日历执行与结果核对") { actions = true }
                    }
                }.font(.subheadline)
                if let conversation = task.conversationId {
                    NavigationLink { ChatDetail(store: chat, identity: identity, conversation: conversation) } label: {
                        AppCard { FeatureLabel(title: "打开相关对话", subtitle: "查看讨论与持久结果", symbol: "bubble.left") }
                    }.buttonStyle(.plain)
                }
                if let error { InlineNotice(text: error, symbol: "exclamationmark.circle") }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("任务详情").navigationBarTitleDisplayMode(.inline)
        .disabled(busy)
        .task { await reload() }
        .refreshable { await reload() }
        .sheet(isPresented: $editing) { TaskEditForm(task: task, identity: identity) { Task { await reload() }; didChange() } }
        .sheet(isPresented: $actions) { ActionCenter(identity: identity, account: account, chat: chat, didChangeTasks: didChange) }
        .confirmationDialog("取消这项任务？", isPresented: $confirmCancel) {
            Button("取消任务", role: .destructive) { Task { await command("cancel") } }
        } message: { Text("未开始的工作会按现有规则撤销，已开始的日历操作仍需核对实际结果。") }
        .confirmationDialog(retry == "publish" ? "重新发布这个结果？" : "重新执行这次提醒？", isPresented: Binding(get: { retry != nil }, set: { if !$0 { retry = nil } })) {
            if let mode = retry { Button(mode == "publish" ? "发布结果" : "重新执行") { Task { await retryOccurrence(mode) } } }
        } message: { Text("服务端会再次校验原任务版本、执行状态与有效期限。") }
    }

    private func date(_ milliseconds: Int64) -> String {
        Date(timeIntervalSince1970: Double(milliseconds) / 1000).formatted(date: .abbreviated, time: .shortened)
    }

    private func reload() async {
        do {
            let data = try await identity.productRequest("GET", "v1/tasks/" + task.id.uuidString.lowercased())
            task = try productDecode(ProductTask.self, from: data)
            if let runID = task.latestRunId {
                let result = try await identity.productRequest("GET", "v1/runs/" + runID.uuidString.lowercased())
                run = try productDecode(TaskRunInfo.self, from: result)
            }
            error = nil
        } catch { self.error = productErrorText(error) }
    }

    private func command(_ command: String) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            let key = UUID()
            _ = try await identity.productRequest("PATCH", "v1/tasks/" + task.id.uuidString.lowercased(),
                payload: productBody(["expected_version":task.taskVersion,"command":command,"idempotency_key":key.uuidString.lowercased()]), requestID: key)
            await reload()
            didChange()
        } catch { self.error = productErrorText(error) }
    }

    private func retryOccurrence(_ mode: String) async {
        guard !busy, let occurrence = task.latestOccurrenceId else { return }
        busy = true
        defer { busy = false }
        do {
            let key = UUID()
            _ = try await identity.productRequest("POST", "v1/tasks/" + task.id.uuidString.lowercased() + "/occurrences/" + occurrence.uuidString.lowercased() + "/retry",
                payload: productBody(["expected_version":task.taskVersion,"mode":mode,"idempotency_key":key.uuidString.lowercased()]), requestID: key)
            await reload()
            didChange()
        } catch { self.error = productErrorText(error) }
    }
}

private struct TaskEditForm: View {
    let task: ProductTask
    let identity: IdentityStore
    let didSave: () -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var instruction: String
    @State private var expiry: Date
    @State private var delay: Int
    @State private var key = UUID()
    @State private var saving = false
    @State private var error: String?

    init(task: ProductTask, identity: IdentityStore, didSave: @escaping () -> Void) {
        self.task = task
        self.identity = identity
        self.didSave = didSave
        _instruction = State(initialValue: task.instruction ?? "")
        _expiry = State(initialValue: Date(timeIntervalSince1970: Double(task.expiresAtMs) / 1000))
        _delay = State(initialValue: max(1, Int(task.maxDelayMs / 60000)))
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("提醒内容") { TextField("提醒内容", text: $instruction, axis: .vertical).lineLimit(3...8).accessibilityIdentifier("task.edit.instruction") }
                Section("有效范围") {
                    DatePicker("截止时间", selection: $expiry, in: ...Date(timeIntervalSince1970: Double(task.expiresAtMs) / 1000))
                    Stepper("允许迟到 \(delay) 分钟", value: $delay, in: 1...max(1, Int(task.maxDelayMs / 60000)))
                        .disabled(task.maxDelayMs < 60000)
                    Text("可以修改提醒内容，或缩短有效期与迟到窗口。条件变更需要重新确认新的提醒。")
                        .font(.footnote).foregroundStyle(.secondary)
                }
                Button("保存修改") { Task { await save() } }.disabled(saving || instruction.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                if let error { Text(error).foregroundStyle(.secondary) }
            }
            .navigationTitle("编辑提醒").navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(saving) } }
            .onChange(of: instruction) { key = UUID() }
            .onChange(of: expiry) { key = UUID() }
            .onChange(of: delay) { key = UUID() }
        }
    }

    private func save() async {
        guard !saving else { return }
        saving = true
        defer { saving = false }
        do {
            var changes: [String: Any] = ["instruction":instruction]
            // Send only edited limits so older millisecond values retain their precision.
            let originalExpiry = Date(timeIntervalSince1970: Double(task.expiresAtMs) / 1000)
            if expiry != originalExpiry { changes["expires_at_ms"] = Int64(expiry.timeIntervalSince1970 * 1000) }
            if delay != max(1, Int(task.maxDelayMs / 60000)) { changes["max_delay_ms"] = delay * 60000 }
            _ = try await identity.productRequest("PATCH", "v1/tasks/" + task.id.uuidString.lowercased(),
                payload: productBody(["expected_version":task.taskVersion,"command":"update","idempotency_key":key.uuidString.lowercased(),"changes":changes]), requestID: key)
            didSave()
            dismiss()
        } catch { self.error = productErrorText(error) }
    }
}
