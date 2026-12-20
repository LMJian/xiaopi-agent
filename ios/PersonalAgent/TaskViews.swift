import Foundation
import Identity
import SwiftUI

enum ReminderRecurrence: String, Codable, CaseIterable, Identifiable {
    case once, daily, weekdays, weekly

    var id: String { rawValue }
    var title: String {
        switch self {
        case .once: "仅一次"
        case .daily: "每天"
        case .weekdays: "工作日"
        case .weekly: "每周自选"
        }
    }
}

struct ReminderSchedule: Codable {
    let timeZone: String
    let firstFireAtMs: Int64
    let recurrence: ReminderRecurrence
    let weekDays: [Int]?
    let nextFireAtMs: Int64?

    static let dayNames = ["一", "二", "三", "四", "五", "六", "日"]
    var frequency: String {
        guard recurrence == .weekly, let weekDays, !weekDays.isEmpty,
              weekDays.allSatisfy({ (1...7).contains($0) }) else { return recurrence.title }
        return "每周" + weekDays.map { Self.dayNames[$0 - 1] }.joined(separator: "、")
    }
    var first: Date { Date(timeIntervalSince1970: Double(firstFireAtMs) / 1000) }
    var firstDescription: String { formatted(first) }
    var nextDescription: String? {
        nextFireAtMs.map { formatted(Date(timeIntervalSince1970: Double($0) / 1000)) }
    }
    private func formatted(_ value: Date) -> String {
        value.formatted(Date.FormatStyle(date: .abbreviated, time: .shortened, timeZone: TimeZone(identifier: timeZone) ?? .gmt))
    }

    static func arguments(first: Date, zone: String, recurrence: ReminderRecurrence, weekDays: Set<Int>) -> [String: Any] {
        var result: [String: Any] = ["first_fire_at_ms": first.timeIntervalSince1970.milliseconds,
                                     "time_zone": zone, "recurrence": recurrence.rawValue]
        if recurrence == .weekly { result["week_days"] = weekDays.sorted() }
        return result
    }
}

extension ProductTask {
    var title: String { instruction ?? (goalKind == "action" ? "日历安排" : kind == "proactive_topic" ? "任务回顾" : kind == "scheduled" ? "定时提醒" : "条件提醒") }
    var ended: Bool { lifecycleState != "open" || intentState == "canceled" }
    var statusText: String {
        let stage = detail.stage
        if kind == "event", ["working", "waiting_condition", "completed", "failed"].contains(stage),
           let status = triggerText(detail.deviceTrigger?.state) { return status }
        if kind == "scheduled", stage == "completed", publicationState == "committed" { return "提醒消息已发布" }
        if kind == "scheduled", stage == "waiting_schedule", schedule?.nextFireAtMs == nil { return "没有后续提醒时间" }
        if goalKind == "action", stage == "completed", operationState == "succeeded" { return "日历已写入并回传" }
        return ["awaiting_approval":"等你确认", "waiting_device":"等待原设备", "working":"正在处理", "needs_reconciliation":"结果待核对", "publication_failed":"结果待同步", "waiting_condition":"等待条件满足", "waiting_schedule":"等待提醒时间", "needs_input":"需要补充信息", "blocked":"需要检查权限或设备", "completed":"已完成", "paused":"已暂停", "canceled":"已取消", "expired":"已过期", "failed":"本次尝试未完成"][stage] ?? "状态待确认"
    }
    func allows(_ action: String) -> Bool {
        detail.allowedActions.contains(action)
    }
    var canRetryCompute: Bool { allows("retry_compute") }
    var needsAttention: Bool {
        canRetryCompute || ["awaiting_approval", "waiting_device", "needs_reconciliation", "publication_failed", "blocked", "needs_input"].contains(detail.stage)
    }
}

private enum TaskListStatus: String {
    case active, paused, ended
}

@MainActor
private final class TaskListStore: ObservableObject {
    @Published private(set) var items: [ProductTask] = []
    @Published private(set) var listState: ListLoadState = .idle
    @Published private(set) var cursor: String?
    @Published private(set) var status: TaskListStatus = .active
    @Published private(set) var pending: [PendingApproval] = []
    private var generation = UUID()
    let identity: IdentityStore

    init(identity: IdentityStore) { self.identity = identity }

    @Published private(set) var attention: [ProductTask] = []
    @Published private(set) var attentionLoading = false
    @Published private(set) var attentionFailure: String?
    private var attentionCursor: String?
    private var pendingCursor: String?
    private var attentionRequest = UUID()

    var moreAttention: Bool { attentionCursor != nil || pendingCursor != nil }

    // The two feeds use independent cursors. Even an empty task page may have a successor.
    func loadPending(more: Bool = false) async {
        guard status == .active, !Task.isCancelled, !more || (!attentionLoading && moreAttention) else { return }
        let request = UUID()
        attentionRequest = request
        attentionLoading = true
        defer { if request == attentionRequest { attentionLoading = false } }
        var failures: [String] = []
        if !more || attentionCursor != nil {
            do {
                let suffix = more ? attentionCursor.map { "&cursor=" + $0 } ?? "" : ""
                let data = try await identity.productRequest("GET", "v1/tasks?status=attention" + suffix)
                let page = try productDecode(TaskPage.self, from: data)
                guard request == attentionRequest, !Task.isCancelled else { return }
                let existing = Set(attention.map(\.id))
                attention = more ? attention + page.items.filter { !existing.contains($0.id) } : page.items
                attentionCursor = page.nextCursor
            } catch { failures.append("待处理任务") }
        }
        guard request == attentionRequest, !Task.isCancelled else { return }
        if !more || pendingCursor != nil {
            do {
                let suffix = more ? pendingCursor.map { "&cursor=" + $0 } ?? "" : ""
                let data = try await identity.productRequest("GET", "v1/approvals?state=pending" + suffix)
                let page = try productDecode(PermissionPage.self, from: data)
                guard request == attentionRequest, !Task.isCancelled else { return }
                let existing = Set(pending.map(\.id))
                pending = more ? pending + page.items.filter { !existing.contains($0.id) } : page.items
                pendingCursor = page.nextCursor
            } catch { failures.append("审批") }
        }
        guard request == attentionRequest, !Task.isCancelled else { return }
        attentionFailure = failures.isEmpty ? nil : failures.joined(separator: "和") + "未能更新。"
    }

    func select(_ status: TaskListStatus) {
        guard self.status != status else { return }
        generation = UUID()
        attentionRequest = UUID()
        attentionLoading = false
        items = []
        cursor = nil
        listState = .idle
        self.status = status
    }

    func load(more: Bool = false) async {
        guard !Task.isCancelled, !more || (!listState.isLoading && cursor != nil) else { return }
        let requestGeneration = UUID()
        generation = requestGeneration
        let previous: ListLoadState = listState.isLoading ? (items.isEmpty ? .idle : .loaded) : listState
        listState = .loading
        do {
            let suffix = more ? cursor.map { "&cursor=" + $0 } ?? "" : ""
            let data = try await identity.productRequest("GET", "v1/tasks?status=" + status.rawValue + suffix)
            let page = try productDecode(TaskPage.self, from: data)
            try Task.checkCancellation()
            guard generation == requestGeneration else { return }
            if more {
                let known = Set(items.map(\.id))
                items.append(contentsOf: page.items.filter { !known.contains($0.id) })
            } else { items = page.items }
            cursor = page.nextCursor
            listState = .loaded
        } catch {
            guard generation == requestGeneration else { return }
            listState = Task.isCancelled ? previous : .failed(productErrorText(error), more: more)
        }
    }
}

struct TodayReminders: View {
    @StateObject private var store: TaskListStore
    @Environment(\.scenePhase) private var scene

    init(identity: IdentityStore) {
        _store = StateObject(wrappedValue: TaskListStore(identity: identity))
    }

    var body: some View {
        let reminders = store.items.filter { task in
            guard !task.ended, task.intentState == "active", let next = task.schedule?.nextFireAtMs else { return false }
            return Calendar.current.isDateInToday(Date(timeIntervalSince1970: Double(next) / 1000))
        }.sorted { ($0.schedule?.nextFireAtMs ?? 0) < ($1.schedule?.nextFireAtMs ?? 0) }
        Section("今日定时提醒") {
            ForEach(reminders) { task in
                if let next = task.schedule?.nextFireAtMs {
                    LabeledContent(task.title) {
                        Text(Date(timeIntervalSince1970: Double(next) / 1000), style: .time)
                    }
                }
            }
            ListLoadFeedback(state: store.listState, isEmpty: reminders.isEmpty, retry: { more in
                Task { await store.load(more: more) }
            }) {
                Text(store.cursor == nil ? "今天没有待触发的定时提醒。" : "已加载的任务中没有今日定时提醒。")
                    .foregroundStyle(.secondary)
            }
            if store.cursor != nil && !store.listState.hasPageRetry {
                Button("加载更多任务") { Task { await store.load(more: true) } }.disabled(store.listState.isLoading)
            }
        }
        .task(id: scene) { if scene == .active { await store.load() } }
    }
}

struct TasksHome: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    let didChangeTasks: () -> Void
    @StateObject private var store: TaskListStore
    @State private var create = false
    @State private var actions = false
    @State private var selectedOperation: UUID?
    @ObservedObject private var inbox: CalendarInbox
    @EnvironmentObject private var deviceRules: DeviceRules
    @Environment(\.scenePhase) private var scene

    init(identity: IdentityStore, chat: ConversationStore, account: UUID, didChangeTasks: @escaping () -> Void) {
        self.identity = identity
        self.chat = chat
        self.account = account
        self.didChangeTasks = didChangeTasks
        self.inbox = chat.calendarInbox
        _store = StateObject(wrappedValue: TaskListStore(identity: identity))
    }

    private var emptyState: (title: String, explanation: String) {
        switch store.status {
        case .active: return ("这里等着你的下一件事", "创建提醒后，小皮会在这里跟进状态。")
        case .paused: return ("没有已暂停的任务", "你暂停的任务会留在这里，方便之后继续。")
        case .ended: return ("没有已结束的任务", "任务完成、取消或过期后，可以在这里回看。")
        }
    }

    private var attentionTasks: [ProductTask] {
        let known = Set(store.attention.map(\.id))
        // A write can still be "working" on the server while this device waits to upload its result.
        let operations = Set(store.pending.map(\.operationId) + uploads.map { $0.command.operationId })
        return store.attention + store.items.filter {
            !known.contains($0.id) && ($0.needsAttention || $0.operationId.map(operations.contains) == true)
        }
    }

    private var uploads: [CalendarRecord] {
        inbox.records.filter { $0.canRetryUpload && $0.command.originDeviceId == identity.snapshot?.deviceID }
    }

    @ViewBuilder private var attentionSection: some View {
        let tasks = attentionTasks
        let operations = Set(tasks.compactMap(\.operationId))
        let standalone = store.pending.filter { !operations.contains($0.operationId) }
        let represented = operations.union(standalone.map(\.operationId))
        let unreported = uploads.filter { !represented.contains($0.command.operationId) }
        if !tasks.isEmpty || !standalone.isEmpty || !unreported.isEmpty || store.moreAttention || store.attentionFailure != nil {
            Text("需要你处理").font(.headline).accessibilityAddTraits(.isHeader)
            ForEach(tasks) { task in taskRow(task) }
            ForEach(standalone) { item in
                Button { selectedOperation = item.operationId } label: {
                    AppCard { FeatureLabel(title: item.title, subtitle: "等你确认", symbol: "checkmark.bubble") }
                }.buttonStyle(.plain)
            }
            ForEach(unreported) { record in
                Button { selectedOperation = record.command.operationId } label: {
                    AppCard { FeatureLabel(title: record.command.arguments.title, subtitle: "日历结果待回传", symbol: "arrow.up.circle") }
                }.buttonStyle(.plain)
            }
            if let failure = store.attentionFailure {
                InlineNotice(text: failure)
                Button("重试待处理事项") { Task { await store.loadPending() } }.disabled(store.attentionLoading)
            }
            if store.moreAttention {
                Button("加载更多待处理事项") { Task { await store.loadPending(more: true) } }
                    .disabled(store.attentionLoading)
            }
        }
    }

    private var isEmpty: Bool {
        store.items.isEmpty && (store.status != .active ||
            (store.pending.isEmpty && store.attention.isEmpty && uploads.isEmpty && !store.moreAttention
                && !store.attentionLoading && store.attentionFailure == nil))
    }

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                if store.status == .active { attentionSection }
                Picker("任务状态", selection: Binding(get: { store.status }, set: { store.select($0) })) {
                    Text("进行中").tag(TaskListStatus.active)
                    Text("已暂停").tag(TaskListStatus.paused)
                    Text("已结束").tag(TaskListStatus.ended)
                }.pickerStyle(.segmented)
                let featured = Set(store.status == .active ? attentionTasks.map(\.id) : [])
                ForEach(store.items.filter { !featured.contains($0.id) }) { task in taskRow(task) }
                if store.cursor != nil && !store.listState.hasPageRetry {
                    Button("加载更多任务") { Task { await store.load(more: true) } }.disabled(store.listState.isLoading)
                }
                ListLoadFeedback(state: store.listState, isEmpty: isEmpty,
                                 retry: { more in Task { await store.load(more: more) } }) {
                    AppEmptyState(title: emptyState.title, explanation: emptyState.explanation, symbol: "checkmark.square")
                }
                Button("待处理事项", systemImage: "checkmark.bubble") { actions = true }
                    .buttonStyle(.bordered).controlSize(.large)
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("任务").navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItemGroup(placement: .topBarLeading) {
                NavigationLink {
                    GoalsHome(identity: identity, chat: chat, account: account)
                } label: { Label("长期目标", systemImage: "flag") }
                NavigationLink {
                    ActivityView(identity: identity, chat: chat, inbox: inbox, account: account, didChange: didChangeTasks)
                } label: { Label("执行动态", systemImage: "clock.arrow.circlepath") }
                .accessibilityIdentifier("tasks.activity")
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button("创建提醒", systemImage: "plus") { create = true }.labelStyle(.iconOnly)
            }
        }
        .sheet(isPresented: $create) {
            ReminderForm(identity: identity, chat: chat, conversation: chat.selected) {
                Task { await store.load(); didChangeTasks() }
            }
        }
        .sheet(isPresented: $actions, onDismiss: reload) { ActionCenter(chat: chat, didChangeTasks: didChangeTasks) }
        .sheet(isPresented: Binding(get: { selectedOperation != nil }, set: { if !$0 { selectedOperation = nil } }), onDismiss: reload) {
            ActionCenter(chat: chat, didChangeTasks: didChangeTasks, operationFilter: selectedOperation,
                         findApproval: store.pending.contains(where: { $0.operationId == selectedOperation }))
        }
        .task(id: scene == .active ? store.status : nil) {
            if scene == .active {
                async let pending: Void = store.loadPending()
                await store.load()
                await pending
            }
        }
        .refreshable { await store.load(); await store.loadPending() }
    }

    private func reload() { Task { await store.load(); await store.loadPending() } }

    private func taskRow(_ task: ProductTask) -> some View {
        NavigationLink {
            TaskDetail(task: task, identity: identity, chat: chat, account: account) {
                reload()
                didChangeTasks()
            }
        } label: {
            AppCard {
                Text(task.title).font(.headline).foregroundStyle(.primary)
                if let rule = task.rule {
                    Text(rule.descriptionText).font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                }
                if let schedule = task.schedule, let next = schedule.nextDescription {
                    Text("\(next) · \(schedule.frequency)").font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                }
                StatusPill(text: task.statusText, symbol: task.ended ? "checkmark.circle" : "clock")
                if let operation = task.operationId, uploads.contains(where: { $0.command.operationId == operation }) {
                    Label("日历结果待回传", systemImage: "arrow.up.circle").font(.subheadline)
                }
                if !task.ended, task.intentState == "active", task.originDeviceId == identity.snapshot?.deviceID,
                   let rule = task.rule, let goal = rule.conditions.first(where: { $0.kind == "health.daily_steps" })?.value,
                   let watch = deviceRules.watches.first(where: { $0.rule == rule }), let steps = deviceRules.diagnoses[watch.id]?.steps {
                    Text("今天 \(steps.formatted(.number.precision(.fractionLength(0)))) / \(goal.formatted()) 步")
                        .font(.subheadline).foregroundStyle(.secondary)
                }
            }
        }.buttonStyle(.plain).accessibilityIdentifier("tasks.row." + task.id.uuidString.lowercased())
    }
}

private func triggerText(_ state: String?) -> String? {
    switch state {
    case "queued": "条件已满足，等待发送提醒"
    case "running": "正在准备提醒"
    case "skipped": "本次条件命中未执行"
    case "failed": "本次提醒未送出"
    case "published": "提醒消息已发布"
    case "displayed": "提醒已在设备展示"
    default: nil
    }
}

extension WatchRule {
    var descriptionText: String {
        conditions.map { leaf in
            if leaf.kind == "health.daily_steps", let value = leaf.value { return "当天达到 \(value) 步" }
            if leaf.kind == "location.entered" && leaf.placeRef == "home" { return "进入家附近" }
            if leaf.kind == "location.exited", let place = leaf.place { return "离开\(place.title)附近" }
            if leaf.kind == "health.sleep.completed" { return "主睡眠结束" }
            if leaf.kind == "health.workout.completed" {
                return (["running":"跑步", "walking":"步行训练", "cycling":"骑行"][leaf.activity ?? ""] ?? "训练") + "结束"
            }
            return "条件暂不可识别"
        }.joined(separator: "，且")
    }
}

private struct TaskRunInfo: Decodable {
    let state: String
    let reason: String?
}

private struct CachedTaskDetail: Codable {
    let task: ProductTask
    let updatedAt: Date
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
    @State private var generation = UUID()
    @State private var updatedAt: Date?
    @State private var showingCache = false
    @Environment(\.scenePhase) private var scene
    @EnvironmentObject private var deviceRules: DeviceRules

    // Completion watches are per task, so two identical rules may report unrelated events.
    private var matchingWatches: [WatchDefinition] {
        guard let rule = task.rule, task.intentState == "active", !task.ended else { return [] }
        let candidates = deviceRules.watches.filter {
            $0.rule == rule && ($0.effectiveFromMs == nil || $0.expiresAtMs == task.expiresAtMs)
        }
        if let event = task.detail.deviceTrigger?.eventId,
           let match = candidates.first(where: { deviceRules.diagnoses[$0.id]?.eventID == event }) {
            return [match]
        }
        return candidates
    }

    private var ambiguousWatch: String {
        "有多条相同条件的监听，暂时无法对应到这条提醒。请在任务时间线核对结果。"
    }

    private var reminderCheck: String {
        if showingCache { return "当前仅有缓存。下拉刷新后再确认执行状态。" }
        if task.intentState == "canceled" { return "已取消，后续不会触发。可以在时间线查看过去的执行记录。" }
        if task.intentState == "paused" { return "已暂停。需要继续接收时，请在管理任务中恢复。" }
        if task.detail.stage == "expired" { return "已到截止时间。仍需提醒时请新建任务。" }
        if task.allows("retry_publication") { return "执行结果尚未发布。可在下方重试发布，无需重新执行。" }
        if task.canRetryCompute { return "这次执行失败。可在下方重新执行失败的提醒。" }
        if task.detail.deviceTrigger?.state == "displayed" { return "设备已回报展示提醒。可打开原始结果查看内容。" }
        if task.detail.deviceTrigger?.state == "published" || task.publicationState == "committed" {
            return "消息已发布，尚未确认设备展示。可查看原始结果与任务时间线。"
        }
        if task.detail.stage == "failed" || task.detail.deviceTrigger?.state == "skipped" {
            return "本次提醒未送出。请在时间线查看原因，当前无法重试。"
        }
        if task.detail.stage == "working" || ["queued", "running"].contains(task.detail.deviceTrigger?.state ?? "") {
            return "服务端正在处理。稍后下拉刷新查看结果。"
        }
        if task.ended { return "任务已结束。请在时间线查看最后一次执行记录。" }
        if task.kind == "scheduled" {
            guard let next = task.schedule?.nextDescription else { return "暂时查不到下次提醒时间。下拉刷新或检查截止时间。" }
            return "下一次计划在 " + next + "，到时请在相关对话中查看。"
        }
        guard task.originDeviceId == identity.snapshot?.deviceID else { return "请在原 iPhone 检查权限和监听规则。这台设备无法读取原设备的状态。" }
        let matches = matchingWatches
        guard let rule = task.rule, let watch = matches.first else {
            return "此设备还没有对应规则。请点「立即检查」同步。"
        }
        if let place = rule.place, !deviceRules.hasLocation(for: place) {
            return deviceRules.setupStatus(for: place)
        }
        guard matches.count == 1 else { return ambiguousWatch }
        guard let diagnosis = deviceRules.diagnoses[watch.id] else { return "尚无本机检查记录。请点「立即检查」。" }
        if let state = diagnosis.eventStatus, diagnosis.eventID != task.detail.deviceTrigger?.eventId {
            return "本机规则最近记录为「" + state + "」。本次任务是否收到仍待确认，请检查网络后重新同步。"
        }
        if let health = diagnosis.healthStatus {
            if rule.conditions.contains(where: { $0.kind == "health.daily_steps" }) && diagnosis.steps == nil {
                return "暂时无法确认步数，可能没有样本或未授权。请检查健康 App 的读取权限。"
            }
            return "最近一次本机检查为「" + health + "」。请在设备诊断中核对全部条件。"
        }
        return "本机尚未确认条件满足。请查看设备诊断并核对权限。"
    }

    private var taskStatus: String {
        guard task.goalKind == "action", let operation = task.operationId, task.disputed != true,
              task.operationState != "succeeded", task.operationState != "failed",
              let record = chat.calendarInbox.records.first(where: { $0.command.operationId == operation }) else {
            return task.statusText
        }
        switch record.state {
        case "succeeded": return record.uploaded ? "日历已写入并回传" : "已写入日历，待回传"
        case "claiming", "started", "unconfirmed", "unknown": return "日历写入结果待核对"
        default: return task.statusText
        }
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                PageHeading(title: task.title, subtitle: task.rule?.descriptionText ?? (task.kind == "scheduled" ? "到时间后，提醒会发到相关对话。" : "查看这件事的实际进展。"))
                StatusPill(text: taskStatus)
                    .accessibilityIdentifier(task.detail.deviceTrigger == nil ? "task.status" : "task.deviceTrigger")
                if task.kind == "scheduled" || task.kind == "event" {
                    VStack(alignment: .leading, spacing: 5) {
                        Label("提醒自查", systemImage: "checklist").font(.headline)
                        Text(reminderCheck).font(.subheadline).accessibilityIdentifier("task.checkExplanation")
                    }
                }
                if let schedule = task.schedule {
                    AppCard {
                        LabeledContent("提醒频率", value: schedule.frequency)
                        if let next = schedule.nextDescription { LabeledContent("下一次", value: next).accessibilityIdentifier("task.nextReminder") }
                        LabeledContent("时区", value: schedule.timeZone)
                    }.font(.subheadline)
                }
                if let updatedAt {
                    Text((showingCache ? "缓存 · " : "已同步 · ") + updatedAt.formatted(date: .abbreviated, time: .shortened))
                        .font(.caption).foregroundStyle(.secondary)
                }
                if let context = TaskChatContext(task: task, mode: "revise") {
                    NavigationLink { ChatDetail(store: chat, identity: identity, conversation: context.conversationId, taskContext: context, didChangeTasks: didChange) } label: {
                        AppCard { FeatureLabel(title: "继续处理这件事", subtitle: "保留原任务，修改后重新确认", symbol: "arrow.triangle.branch") }
                    }.buttonStyle(.plain).accessibilityIdentifier("task.continue")
                }
                if let context = TaskChatContext(task: task, mode: "review") {
                    NavigationLink { ChatDetail(store: chat, identity: identity, conversation: context.conversationId, taskContext: context, didChangeTasks: didChange) } label: {
                        AppCard { FeatureLabel(title: "回看任务", subtitle: "根据当前事实解释进展", symbol: "text.bubble") }
                    }.buttonStyle(.plain).accessibilityIdentifier("task.review")
                }
                if let rule = task.rule {
                    AppCard {
                        Text("提醒条件").font(.headline)
                        Text(rule.descriptionText)
                        LabeledContent("时区", value: rule.window.timeZone).font(.subheadline)
                        if task.originDeviceId == identity.snapshot?.deviceID {
                            let matches = matchingWatches
                            if let watch = matches.first {
                                if matches.count == 1 {
                                    DisclosureGroup("设备诊断") {
                                        RuleDiagnosisRows(watch: watch, deviceRules: deviceRules)
                                            .font(.subheadline)
                                    }
                                } else {
                                    Text(ambiguousWatch).font(.subheadline).foregroundStyle(.secondary)
                                }
                                if let health = rule.conditions.first(where: { $0.kind == "health.workout.completed" || $0.kind == "health.sleep.completed" }) {
                                    Button("设置健康读取权限") { Task { await deviceRules.authorizeHealth(kind: health.kind); await reload() } }
                                }
                                if matches.count == 1, deviceRules.diagnoses[watch.id]?.healthStatus == "暂无可读步数" {
                                    Text("可在健康 App 检查小皮的步数读取权限。").font(.caption)
                                    Button("设置步数权限") { Task { await deviceRules.authorizeHealth() } }
                                }
                                if let place = rule.place, !deviceRules.hasLocation(for: place) {
                                    PlaceSetup(deviceRules: deviceRules, place: place)
                                }
                            } else if task.intentState == "active" && !task.ended {
                                Text("这台 iPhone 尚未收到对应的监听规则。")
                                    .font(.subheadline).foregroundStyle(.secondary)
                            }
                            Button("立即检查") {
                                Task {
                                    await deviceRules.checkNow()
                                    await reload()
                                }
                            }
                            .accessibilityIdentifier("task.checkDeviceRule")
                        }
                    }
                }
                AppCard {
                    Text("有效期与设备").font(.headline)
                    LabeledContent("截止", value: date(task.expiresAtMs))
                    if task.goalKind == "action" { Text("续办与审批共用首次确定的截止时间。").font(.caption).foregroundStyle(.secondary) }
                    LabeledContent("允许迟到", value: "\(task.maxDelayMs / 60000) 分钟")
                    if let device = task.originDeviceId {
                        LabeledContent(task.goalKind == "action" ? "最初设备" : "执行设备", value: device == identity.snapshot?.deviceID ? "当前 iPhone" : "原 iPhone")
                    }
                    LabeledContent("创建于", value: date(task.createdAtMs))
                }.font(.subheadline)
                if task.kind == "proactive_topic" {
                    NavigationLink { TopicPanel(identity: identity) } label: {
                        AppCard { FeatureLabel(title: "任务回顾设置", subtitle: "授权、频率与静默时段", symbol: "sparkles") }
                    }.buttonStyle(.plain)
                } else if ["edit_reminder", "pause", "resume", "cancel"].contains(where: task.allows) {
                    AppCard {
                        Text("管理任务").font(.headline)
                        if task.allows("edit_reminder") { Button("编辑提醒") { editing = true } }
                        if task.allows("pause") { Button("暂停任务") { Task { await command("pause") } } }
                        if task.allows("resume") { Button("恢复任务") { Task { await command("resume") } } }
                        if task.allows("cancel") { Button("取消任务", role: .destructive) { confirmCancel = true } }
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
                    if task.allows("retry_publication") {
                        Button("重试发布结果") { retry = "publish" }
                    }
                    if task.canRetryCompute { Button("重新执行失败的提醒") { retry = "compute" } }
                    if !task.allows("open_approval"), task.operationId != nil || task.operationState != nil {
                        Button("日历执行与结果核对") { actions = true }
                    }
                }.font(.subheadline)
                if task.allows("open_approval") { Button("处理当前审批") { actions = true }.accessibilityIdentifier("task.openApproval") }
                NavigationLink { TaskTimelineView(identity: identity, chat: chat, account: account, task: task) } label: {
                    AppCard { FeatureLabel(title: "任务时间线", subtitle: "审批、实际结果、消息与展示记录", symbol: "list.bullet.rectangle") }
                }.buttonStyle(.plain).accessibilityIdentifier("task.timeline")
                if let message = task.detail.resultMessageId {
                    let conversation = task.detail.conversationId
                    NavigationLink { ChatDetail(store: chat, identity: identity, conversation: conversation, locator: MessageLocator(conversation: conversation, message: message)) } label: {
                        AppCard { FeatureLabel(title: "查看原始结果", subtitle: "联网查看对话中的结果消息", symbol: "doc.text.magnifyingglass") }
                    }.buttonStyle(.plain)
                }
                NavigationLink { ChatDetail(store: chat, identity: identity, conversation: task.conversationId) } label: {
                    AppCard { FeatureLabel(title: "打开相关对话", subtitle: "回到这项任务的对话", symbol: "bubble.left") }
                }.buttonStyle(.plain)
                if let error { InlineNotice(text: error, symbol: "exclamationmark.circle") }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("任务详情").navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button("刷新任务状态", systemImage: "arrow.clockwise") { Task { await reload() } }
                    .labelStyle(.iconOnly)
                    .accessibilityIdentifier("task.refresh")
            }
        }
        .disabled(busy)
        .task(id: scene) { if scene == .active { loadCache(); await reload() } }
        .onDisappear { generation = UUID() }
        .refreshable { await reload() }
        .sheet(isPresented: $editing) { TaskEditForm(task: task, identity: identity) { Task { await reload() }; didChange() } }
        .sheet(isPresented: $actions, onDismiss: { Task { await reload(); didChange() } }) {
            ActionCenter(chat: chat, didChangeTasks: didChange, operationFilter: task.operationId ?? task.detail.latestOccurrence?.operationId,
                         findApproval: task.allows("open_approval"))
        }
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

    private var cacheURL: URL {
        identity.localProductDirectory(account).appendingPathComponent("task-" + task.id.uuidString.lowercased() + ".json")
    }

    private func accepts(_ incoming: ProductTask) -> Bool {
        guard incoming.id == task.id, incoming.taskVersion >= task.taskVersion,
              incoming.timelineSeq >= task.timelineSeq else { return false }
        // A recurring reminder advances its timeline without changing its task version.
        if incoming.taskVersion == task.taskVersion, incoming.timelineSeq == task.timelineSeq,
           let old = task.detail.latestOccurrence {
            guard incoming.detail.latestOccurrence?.occurrenceId == old.occurrenceId else { return false }
            if let operation = old.operationId {
                guard incoming.detail.latestOccurrence?.operationId == operation,
                      (incoming.detail.latestOccurrence?.operationVersion ?? 0) >= (old.operationVersion ?? 0) else { return false }
            }
        }
        return true
    }

    private func loadCache() {
        guard identity.snapshot?.userID == account, updatedAt == nil,
              let data = try? Data(contentsOf: cacheURL),
              let saved = try? JSONDecoder().decode(CachedTaskDetail.self, from: data), accepts(saved.task) else { return }
        task = saved.task
        updatedAt = saved.updatedAt
        showingCache = true
    }

    private func reload() async {
        let request = UUID()
        generation = request
        guard identity.snapshot?.userID == account else { return }
        do {
            let data = try await identity.productRequest("GET", "v1/tasks/" + task.id.uuidString.lowercased())
            let incoming = try productDecode(ProductTask.self, from: data)
            guard generation == request, identity.snapshot?.userID == account, accepts(incoming) else { return }
            task = incoming
            run = nil
            let now = Date()
            updatedAt = now
            showingCache = false
            error = nil
            do {
                try FileManager.default.createDirectory(at: cacheURL.deletingLastPathComponent(), withIntermediateDirectories: true)
                try JSONEncoder().encode(CachedTaskDetail(task: incoming, updatedAt: now)).write(to: cacheURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
                var url = cacheURL
                var values = URLResourceValues()
                values.isExcludedFromBackup = true
                try url.setResourceValues(values)
            } catch { self.error = "当前状态已同步，本机缓存暂未保存。" }
            if let runID = incoming.latestRunId {
                let result = try await identity.productRequest("GET", "v1/runs/" + runID.uuidString.lowercased())
                guard generation == request, identity.snapshot?.userID == account, task.latestRunId == runID else { return }
                run = try productDecode(TaskRunInfo.self, from: result)
            }
        } catch {
            guard generation == request, identity.snapshot?.userID == account else { return }
            showingCache = updatedAt != nil
            self.error = productErrorText(error)
        }
    }

    private func command(_ command: String) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            let key = UUID()
            _ = try await identity.productRequest("PATCH", "v1/tasks/" + task.id.uuidString.lowercased(),
                payload: productBody(["expected_version":task.taskVersion,"command":command,"idempotency_key":key.uuidString.lowercased()]), requestID: key)
            if let id = task.detail.latestOccurrence?.approvalId { ApprovalFollowup.remove(id, identity: identity) }
            await reload()
            didChange()
        } catch { let message = productErrorText(error); if (error as? IdentityError)?.status == 409 { await reload() }; self.error = message }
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
        } catch { let message = productErrorText(error); if (error as? IdentityError)?.status == 409 { await reload() }; self.error = message }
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
    @State private var reschedule = false
    @State private var first: Date
    @State private var zone: String
    @State private var recurrence: ReminderRecurrence
    @State private var weekDays: Set<Int>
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
        let startingTime = task.schedule?.nextFireAtMs.map { Date(timeIntervalSince1970: Double($0) / 1000) }
        _first = State(initialValue: max(startingTime ?? .now, .now.addingTimeInterval(120)))
        _zone = State(initialValue: task.schedule?.timeZone ?? TimeZone.current.identifier)
        _recurrence = State(initialValue: task.schedule?.recurrence ?? .once)
        _weekDays = State(initialValue: Set(task.schedule?.weekDays ?? []))
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("提醒内容") { TextField("提醒内容", text: $instruction, axis: .vertical).lineLimit(3...8).accessibilityIdentifier("task.edit.instruction") }
                if task.schedule != nil {
                    Section("提醒时间") {
                        Toggle("更改提醒时间或频率", isOn: $reschedule)
                        if reschedule {
                            ScheduleFields(first: $first, zone: $zone, recurrence: $recurrence, weekDays: $weekDays, expiry: expiry)
                        }
                    }
                }
                Section("有效范围") {
                    DatePicker("截止时间", selection: $expiry, in: ...Date(timeIntervalSince1970: Double(task.expiresAtMs) / 1000))
                    Stepper("允许迟到 \(delay) 分钟", value: $delay, in: 1...max(1, Int(task.maxDelayMs / 60000)))
                        .disabled(task.maxDelayMs < 60000)
                    Text("可以修改提醒内容，或缩短有效期与迟到窗口。条件变更需要重新确认新的提醒。")
                        .font(.footnote).foregroundStyle(.secondary)
                }
                Button("保存修改") { Task { await save() } }
                    .disabled(saving || instruction.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ||
                              (reschedule && (first >= expiry || !ScheduleFields.valid(first: first, zone: zone, recurrence: recurrence, weekDays: weekDays))))
                if let error { Text(error).foregroundStyle(.secondary) }
            }
            .navigationTitle("编辑提醒").navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(saving) } }
            .onChange(of: instruction) { key = UUID() }
            .onChange(of: expiry) { key = UUID() }
            .onChange(of: delay) { key = UUID() }
            .onChange(of: reschedule) { key = UUID() }
            .onChange(of: first) { key = UUID() }
            .onChange(of: recurrence) { key = UUID() }
            .onChange(of: weekDays) { key = UUID() }
            .onChange(of: zone) { key = UUID() }
        }
    }

    private func save() async {
        guard !saving else { return }
        saving = true
        defer { saving = false }
        do {
            var changes: [String: Any] = ["instruction":instruction]
            if reschedule { changes["schedule"] = ReminderSchedule.arguments(first: first, zone: zone, recurrence: recurrence, weekDays: weekDays) }
            // Omitting untouched limits preserves sub-minute precision.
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

private struct TaskTimelineItem: Codable, Identifiable {
    let seq: Int64
    let kind: String
    let recordedAtMs: Int64
    let reason: String
    let occurrenceId: UUID?
    let operationId: UUID?
    let resultMessageId: UUID?
    var id: Int64 { seq }
    private var titleMap: [String: String] {
        ["task_created":"任务已建立", "continuation_accepted":"已受理续办", "attempt_started":"开始本次处理", "attempt_ended":"本次处理已结束", "task_paused":"任务已暂停", "task_resumed":"任务已恢复", "task_canceled":"任务已取消", "task_expired":"任务已到期", "task_updated":"任务设置已调整", "approval_required":"等待你确认", "approval_decided":"审批状态已更新", "operation_started":"设备取得执行许可", "operation_result":"操作结果已更新", "message_committed":"结果消息已发布", "notification_accepted":"通知渠道已受理", "notification_failed":"通知发送失败", "notification_suppressed":"未发送通知", "client_stored":"客户端已存储", "client_displayed":"客户端已展示", "publication_retried":"已受理结果发布重试"]
    }
    var known: Bool { titleMap[kind] != nil }
    var title: String {
        if kind == "approval_decided" {
            return ["approved":"你已允许", "denied":"你已拒绝", "expired":"审批已到期", "canceled":"审批已失效"][reason] ?? "审批状态已更新"
        }
        if kind == "operation_result" {
            return ["succeeded":"操作结果已确认完成", "confirmed_done":"用户已核对完成", "failed":"操作结果为未完成", "confirmed_not_done":"用户已核对未完成", "unknown":"等待核对实际结果", "uncertain":"仍需核对实际结果", "disputed":"操作结果存在争议", "canceled":"操作许可已失效"][reason] ?? "操作结果已更新"
        }
        return titleMap[kind] ?? "状态更新"
    }
}

private struct TaskTimelinePage: Codable {
    let lastSeq: Int64
    let items: [TaskTimelineItem]
    let nextAfterSeq: Int64?
}
private struct TimelineCache: Codable {
    let page: TaskTimelinePage
    let updatedAt: Date
}

@MainActor
private final class TaskTimelineStore: ObservableObject {
    @Published var items: [TaskTimelineItem] = []
    @Published var updatedAt: Date?
    @Published var error: String?
    @Published var loading = false
    @Published var more = false
    private var after: Int64 = 0
    private var last: Int64 = 0
    private var generation = UUID()
    private let identity: IdentityStore
    private let account: UUID
    private let task: UUID
    private var cacheURL: URL { identity.localProductDirectory(account).appendingPathComponent("timeline-" + task.uuidString.lowercased() + ".json") }

    init(identity: IdentityStore, account: UUID, task: UUID) {
        self.identity = identity
        self.account = account
        self.task = task
    }
    func invalidate() { generation = UUID(); loading = false }
    func loadCache() {
        guard identity.snapshot?.userID == account, updatedAt == nil,
              let data = try? Data(contentsOf: cacheURL),
              let saved = try? JSONDecoder().decode(TimelineCache.self, from: data) else { return }
        items = saved.page.items.sorted { $0.seq < $1.seq }
        last = saved.page.lastSeq
        updatedAt = saved.updatedAt
    }
    func load(more: Bool = false) async {
        guard !loading, !more || self.more, identity.snapshot?.userID == account else { return }
        let request = UUID()
        generation = request
        loading = true
        defer { if generation == request { loading = false } }
        do {
            let cursor = more ? after : 0
            let data = try await identity.productRequest("GET", "v1/tasks/" + task.uuidString.lowercased() + "/timeline?after_seq=\(cursor)&limit=20")
            let page = try productDecode(TaskTimelinePage.self, from: data)
            guard generation == request, identity.snapshot?.userID == account, page.lastSeq >= last else { return }
            var merged = Dictionary(uniqueKeysWithValues: items.map { ($0.seq, $0) })
            for item in page.items { merged[item.seq] = item }
            items = merged.values.sorted { $0.seq < $1.seq }
            after = page.nextAfterSeq ?? cursor
            self.more = page.nextAfterSeq != nil && after < page.lastSeq
            last = page.lastSeq
            let now = Date()
            updatedAt = now
            error = nil
            let cache = TaskTimelinePage(lastSeq: last, items: items, nextAfterSeq: page.nextAfterSeq)
            try FileManager.default.createDirectory(at: cacheURL.deletingLastPathComponent(), withIntermediateDirectories: true)
            try JSONEncoder().encode(TimelineCache(page: cache, updatedAt: now)).write(to: cacheURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
            var url = cacheURL
            var values = URLResourceValues()
            values.isExcludedFromBackup = true
            try url.setResourceValues(values)
        } catch {
            if generation == request, identity.snapshot?.userID == account { self.error = productErrorText(error) }
        }
    }
}

private struct TaskTimelineView: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    let task: ProductTask
    @StateObject private var store: TaskTimelineStore
    @Environment(\.scenePhase) private var scene

    init(identity: IdentityStore, chat: ConversationStore, account: UUID, task: ProductTask) {
        self.identity = identity
        self.chat = chat
        self.account = account
        self.task = task
        _store = StateObject(wrappedValue: TaskTimelineStore(identity: identity, account: account, task: task.id))
    }
    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "任务时间线", subtitle: "批准、实际结果、发布与展示分别记录。")
                if let date = store.updatedAt { Text("缓存更新时间 " + date.formatted(date: .abbreviated, time: .shortened)).font(.caption).foregroundStyle(.secondary) }
                ForEach(store.items) { item in
                    AppCard {
                        Text(item.title).font(.headline)
                        Text(Date(timeIntervalSince1970: Double(item.recordedAtMs) / 1000).formatted(date: .abbreviated, time: .shortened))
                            .font(.caption).foregroundStyle(.secondary)
                        if item.known, let message = item.resultMessageId {
                            let conversation = task.detail.conversationId
                            NavigationLink("查看仍可见的结果") {
                                SourceMessageView(identity: identity, chat: chat, account: account, conversation: conversation, message: message)
                            }
                        }
                    }.accessibilityIdentifier("timeline.event.\(item.seq)")
                }
                if store.items.isEmpty && !store.loading { Text("暂无时间线记录").foregroundStyle(.secondary) }
                if store.loading { ProgressView() }
                if store.more { Button("加载更多记录") { Task { await store.load(more: true) } } }
                if let error = store.error { InlineNotice(text: error) }
            }.padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("任务时间线").navigationBarTitleDisplayMode(.inline)
        .task(id: scene) { if scene == .active { store.loadCache(); await store.load() } }
        .onDisappear { store.invalidate() }
        .refreshable { await store.load() }
    }
}

struct SourceMessageView: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    let conversation: UUID
    let message: UUID
    var sourceMemory: UUID? = nil
    var sourceVersion: Int64? = nil
    @State private var content: ChatMessage?
    @State private var error: String?
    @State private var generation = UUID()
    @Environment(\.scenePhase) private var scene

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                if let content {
                    Text(verbatim: content.fallbackText).textSelection(.enabled)
                        .onAppear { chat.displayed(content) }
                    NavigationLink("在对话中查看") {
                        ChatDetail(store: chat, identity: identity, conversation: conversation, locator: MessageLocator(conversation: conversation, message: message))
                    }
                } else if let error { InlineNotice(text: error) } else { ProgressView() }
            }.padding(20)
        }
        .navigationTitle("原始消息").navigationBarTitleDisplayMode(.inline)
        .task(id: scene) { if scene == .active { await load() } else { clear() } }
        .onDisappear { clear() }
        .onReceive(NotificationCenter.default.publisher(for: .xiaopiSourcesChanged)) { notice in
            guard let change = notice.object as? SourceInvalidation, change.account == account,
                  change.conversation == conversation || sourceMemory != nil && change.memory == sourceMemory else { return }
            clear()
            Task { await load() }
        }
        .refreshable { await load() }
    }
    private func clear() { generation = UUID(); content = nil }
    private func load() async {
        let request = UUID()
        generation = request
        content = nil
        error = nil
        guard identity.snapshot?.userID == account else { return }
        do {
            if let sourceMemory {
                let data = try await identity.productRequest("GET", "v1/memories/" + sourceMemory.uuidString.lowercased() + "/sources")
                let source = try productDecode(MemorySourceSnapshot.self, from: data)
                guard generation == request, identity.snapshot?.userID == account, scene == .active else { return }
                guard source.memoryId == sourceMemory, source.memoryVersion == sourceVersion,
                      source.items.contains(where: { $0.kind == "message" && $0.availability == "available" && $0.conversationId == conversation && $0.messageId == message }) else {
                    error = "记忆或原始来源已变化，请返回刷新。"
                    return
                }
            }
            let data = try await identity.productRequest("GET", "v1/conversations/" + conversation.uuidString.lowercased() + "/messages/" + message.uuidString.lowercased())
            guard generation == request, identity.snapshot?.userID == account, scene == .active else { return }
            content = try productDecode(ChatMessage.self, from: data)
        } catch {
            guard generation == request, identity.snapshot?.userID == account else { return }
            self.error = (error as? IdentityError)?.status == 404 ? "来源消息已不可用。" : "读取失败。" + productErrorText(error)
        }
    }
}
