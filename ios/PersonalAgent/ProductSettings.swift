import Foundation
import Identity
import SwiftUI

func productDecode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .convertFromSnakeCase
    return try decoder.decode(type, from: data)
}

func productBody(_ fields: [String: Any]) throws -> Data {
    try JSONSerialization.data(withJSONObject: fields)
}

struct SourceInvalidation {
    let account: UUID
    let memory: UUID?
    let conversation: UUID?
}

extension Notification.Name {
    static let xiaopiSourcesChanged = Notification.Name("app.personalagent.sourcesChanged")
}

struct MemorySourceReference: Decodable {
    let kind: String
    let availability: String
    let conversationId: UUID?
    let messageId: UUID?
}
struct MemorySourceSnapshot: Decodable {
    let memoryId: UUID
    let memoryVersion: Int64
    let origin: String
    let items: [MemorySourceReference]
}

private struct MemoryItem: Decodable, Identifiable {
    let memoryId: UUID
    let version: Int64
    let content: String
    let origin: String
    let status: String
    let sourceRefs: [String]
    var id: UUID { memoryId }
    var canExport: Bool { status == "active" && origin == "user_explicit" }
}
private struct MemoryPage: Decodable { let items: [MemoryItem]; let nextCursor: String? }

struct MemoryPanel: View {
    let identity: IdentityStore
    var chat: ConversationStore? = nil
    @State private var items: [MemoryItem] = []
    @State private var edit: MemoryItem?
    @State private var delete: MemoryItem?
    @State private var text = ""
    @State private var error: String?
    @State private var source: MemoryItem?
    @State private var cursor: String?
    @State private var loading = false
    @State private var saving = false
    @State private var key = UUID()
    @State private var generation = UUID()
    @State private var editConflict = false
    @State private var exportSelection = Set<UUID>()
    @Environment(\.scenePhase) private var scene

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "小皮记住的事", subtitle: "只有你确认的偏好，才会用于之后的对话。")
                if let account = identity.snapshot?.userID {
                    NavigationLink("导出全部已确认记忆") { MemoryExportView(identity: identity, account: account, memoryIDs: []) }
                    if !exportSelection.isEmpty {
                        NavigationLink("导出已选（\(exportSelection.count)条）") {
                            MemoryExportView(identity: identity, account: account, memoryIDs: Array(exportSelection).sorted { $0.uuidString < $1.uuidString })
                        }
                    }
                }
                ForEach(items) { item in
                    AppCard {
                        Text(item.content).foregroundStyle(.primary).textSelection(.enabled)
                        StatusPill(text: item.status == "candidate" ? "待你确认" : "已生效",
                                   symbol: item.status == "candidate" ? "questionmark.circle" : "checkmark.circle",
                                   tint: item.status == "candidate" ? .secondary : .green)
                        if item.canExport {
                            Toggle("选入导出", isOn: Binding(get: { exportSelection.contains(item.id) }, set: { selected in
                                if selected { exportSelection.insert(item.id) } else { exportSelection.remove(item.id) }
                            })).font(.caption)
                        }
                        Divider()
                        CardActions {
                            Button(item.status == "candidate" ? "查看并确认" : "编辑") {
                                text = item.content
                                key = UUID()
                                editConflict = false
                                edit = item
                            }
                            if chat != nil { Button("查看来源") { source = item } }
                            Button(role: .destructive) { key = UUID(); delete = item } label: {
                                Label("删除", systemImage: "trash").foregroundStyle(Color.primary)
                            }.tint(.red)
                        }.font(.subheadline)
                    }
                }
                if items.isEmpty && !loading && error == nil {
                    AppEmptyState(title: "从你的偏好开始", explanation: "告诉小皮你喜欢怎样的安排，候选偏好会在这里等你确认。", symbol: "brain")
                }
                if loading { ProgressView().frame(maxWidth: .infinity) }
                if cursor != nil { Button("加载更多记忆") { Task { await load(more: true) } } }
                if let error { InlineNotice(text: error) }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("记忆").navigationBarTitleDisplayMode(.inline)
        .task(id: scene) { if scene == .active { await load() } }
        .onChange(of: scene) { _, phase in if phase != .active { generation = UUID(); loading = false } }
        .refreshable { await load() }
        .sheet(isPresented: Binding(get: { edit != nil }, set: { if !$0 { edit = nil } })) {
            if let item = edit {
                NavigationStack {
                    Form {
                        Section("偏好内容") {
                            TextEditor(text: $text).frame(minHeight: 130)
                                .accessibilityIdentifier("memory.content")
                        }
                        Section {
                            Button(item.status == "candidate" ? "确认并启用" : "保存修改") {
                                let content = text
                                Task { if await mutate(item, content: content) { edit = nil } }
                            }
                            .disabled(saving || editConflict || text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                            if let error { Text(error).foregroundStyle(.secondary) }
                        }
                    }
                    .navigationTitle("编辑记忆").navigationBarTitleDisplayMode(.inline)
                    .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { edit = nil }.disabled(saving) } }
                    .onChange(of: text) { key = UUID() }
                }
                .interactiveDismissDisabled(saving)
            }
        }
        .sheet(isPresented: Binding(get: { source != nil }, set: { if !$0 { source = nil } }), onDismiss: { Task { await load() } }) {
            if let source, let chat, let account = identity.snapshot?.userID {
                NavigationStack {
                    MemorySourcePanel(memory: source, identity: identity, chat: chat, account: account)
                        .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { self.source = nil } } }
                }
            }
        }
        .confirmationDialog("删除这条记忆？", isPresented: Binding(get: { delete != nil }, set: { if !$0 { delete = nil } })) {
            if let item = delete { Button("删除", role: .destructive) { Task { _ = await mutate(item, content: nil) } } }
        } message: { Text("原对话和独立确认的任务会保留，相关旧上下文会失效。") }
    }

    private func load(more: Bool = false) async {
        guard !loading, !more || cursor != nil else { return }
        let request = UUID()
        generation = request
        let account = identity.snapshot?.userID
        loading = true
        defer { if generation == request { loading = false } }
        do {
            let suffix = more ? cursor.map { "?cursor=" + $0 } ?? "" : ""
            let data = try await identity.productRequest("GET", "v1/memories" + suffix)
            let page = try productDecode(MemoryPage.self, from: data)
            guard generation == request, identity.snapshot?.userID == account else { return }
            if more {
                let known = Set(items.map(\.id))
                items.append(contentsOf: page.items.filter { !known.contains($0.id) })
            } else { items = page.items }
            cursor = page.nextCursor
            if cursor == nil {
                exportSelection.formIntersection(items.lazy.filter(\.canExport).map(\.id))
            }
            error = nil
        } catch { if generation == request { self.error = productErrorText(error) } }
    }

    private func mutate(_ item: MemoryItem, content: String?) async -> Bool {
        guard !saving else { return false }
        saving = true
        defer { saving = false }
        do {
            var body: [String: Any] = ["expected_version":item.version,"idempotency_key":key.uuidString.lowercased()]
            if let content { body["content"] = content }
            _ = try await identity.productRequest(content == nil ? "DELETE" : "PATCH", "v1/memories/" + item.id.uuidString.lowercased(),
                                                 payload: productBody(body), requestID: key)
            if content == nil { exportSelection.remove(item.id) }
            generation = UUID()
            loading = false
            source = nil
            if let account = identity.snapshot?.userID {
                NotificationCenter.default.post(name: .xiaopiSourcesChanged, object: SourceInvalidation(account: account, memory: item.id, conversation: nil))
            }
            await load()
            return true
        } catch {
            let message = productErrorText(error)
            if (error as? IdentityError)?.status == 409 {
                generation = UUID(); loading = false
                editConflict = true
                await load()
            }
            self.error = message
            return false
        }
    }
}

private struct MemorySourcePanel: View {
    let memory: MemoryItem
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    @State private var snapshot: MemorySourceSnapshot?
    @State private var error: String?
    @State private var generation = UUID()
    @Environment(\.scenePhase) private var scene

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "记忆来源", subtitle: "来源记录形成过程，当前内容以最新确认版本为准。")
                if let snapshot {
                    AppCard {
                        Text(memory.origin == "user_explicit" && memory.status == "active" ? "当前确认内容" : "当前记忆内容").font(.headline)
                        Text(verbatim: memory.content)
                        Text("版本 \(snapshot.memoryVersion)").font(.caption).foregroundStyle(AppStyle.secondaryText)
                    }
                    ForEach(Array(snapshot.items.enumerated()), id: \.offset) { _, source in
                        AppCard {
                            Text("原始消息").font(.headline)
                            if source.kind == "message", source.availability == "available", let conversation = source.conversationId, let message = source.messageId {
                                NavigationLink("联网查看原始消息") {
                                    SourceMessageView(identity: identity, chat: chat, account: account, conversation: conversation, message: message, sourceMemory: memory.id, sourceVersion: snapshot.memoryVersion)
                                }
                            } else { Text("原始来源当前不可访问。").foregroundStyle(.secondary) }
                        }
                    }
                } else if let error { InlineNotice(text: error) } else { ProgressView() }
            }.padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("记忆来源").navigationBarTitleDisplayMode(.inline)
        .task(id: scene) { if scene == .active { await load() } else { clear() } }
        .onDisappear { clear() }
        .onReceive(NotificationCenter.default.publisher(for: .xiaopiSourcesChanged)) { notice in
            guard let change = notice.object as? SourceInvalidation, change.account == account,
                  change.memory == memory.id || change.conversation != nil && snapshot?.items.contains(where: { $0.conversationId == change.conversation }) == true else { return }
            clear()
            Task { await load() }
        }
        .refreshable { await load() }
    }
    private func clear() { generation = UUID(); snapshot = nil }
    private func load() async {
        let request = UUID()
        generation = request
        snapshot = nil
        error = nil
        guard identity.snapshot?.userID == account else { return }
        do {
            let data = try await identity.productRequest("GET", "v1/memories/" + memory.id.uuidString.lowercased() + "/sources")
            let result = try productDecode(MemorySourceSnapshot.self, from: data)
            guard generation == request, identity.snapshot?.userID == account, scene == .active else { return }
            guard result.memoryId == memory.id, result.memoryVersion == memory.version else {
                error = "这条记忆已变化，请返回列表刷新后重试。"
                return
            }
            snapshot = result
        } catch {
            guard generation == request, identity.snapshot?.userID == account else { return }
            self.error = (error as? IdentityError)?.status == 404 ? "记忆或访问权限已变化，请返回刷新。" : "读取失败。" + productErrorText(error)
        }
    }
}

private struct ReviewTopic: Decodable {
    let version: Int64
    let enabled: Bool
    let dataScopes: [String]
    let timeZone: String
    let cooldownSeconds: Int
    let quietStart: String?
    let quietEnd: String?
}
private struct TopicPage: Decodable { let items: [ReviewTopic] }

struct TopicPanel: View {
    let identity: IdentityStore
    @State private var version: Int64?
    @State private var enabled = false
    @State private var tasks = true
    @State private var memories = false
    @State private var cooldown = 86400
    @State private var quiet = false
    @State private var start = "22:00"
    @State private var end = "08:00"
    @State private var saving = false
    @State private var message: String?

    var body: some View {
        Form {
            Toggle("任务回顾", isOn: $enabled)
            if enabled {
                Section("允许只读访问") {
                    Toggle("已完成的任务", isOn: $tasks)
                    Toggle("我确认的记忆", isOn: $memories)
                }
                Section("频率与静默时段") {
                    Picker("最短间隔", selection: $cooldown) {
                        Text("2 小时").tag(7200)
                        Text("每天").tag(86400)
                        Text("每周").tag(604800)
                        if ![7200, 86400, 604800].contains(cooldown) { Text("\(cooldown / 3600) 小时").tag(cooldown) }
                    }
                    Toggle("静默时段", isOn: $quiet)
                    if quiet {
                        TextField("开始时间 HH:mm", text: $start)
                        TextField("结束时间 HH:mm", text: $end)
                    }
                    LabeledContent("时区", value: TimeZone.current.identifier)
                }
            }
            Button(enabled ? "确认并保存授权" : "保存关闭设置") { Task { await save() } }
                .disabled(version == nil || saving || (enabled && !tasks && !memories))
            if let message { Text(message).foregroundStyle(.secondary) }
        }
        .disabled(version == nil || saving)
        .navigationTitle("主动建议")
        .task { await load() }
        .refreshable { await load() }
    }

    private func load() async {
        do {
            let data = try await identity.productRequest("GET", "v1/proactive-topics")
            if let topic = try productDecode(TopicPage.self, from: data).items.first { apply(topic) }
        } catch { message = "暂时无法读取主题设置。" }
    }

    private func apply(_ topic: ReviewTopic) {
        version = topic.version
        enabled = topic.enabled
        tasks = topic.version == 0 || topic.dataScopes.contains("tasks.completed")
        memories = topic.dataScopes.contains("memories.user_explicit")
        cooldown = topic.cooldownSeconds
        quiet = topic.quietStart != nil && topic.quietEnd != nil
        start = topic.quietStart ?? "22:00"
        end = topic.quietEnd ?? "08:00"
    }

    private func save() async {
        guard let version, !saving else { return }
        saving = true
        defer { saving = false }
        var scopes: [String] = []
        if tasks { scopes.append("tasks.completed") }
        if memories { scopes.append("memories.user_explicit") }
        do {
            let data = try await identity.productRequest("PATCH", "v1/proactive-topics/task-review",
                payload: productBody(["expected_version": version, "enabled": enabled, "data_scopes": scopes,
                                      "time_zone": TimeZone.current.identifier, "cooldown_seconds": cooldown,
                                      "quiet_start": quiet ? start : "", "quiet_end": quiet ? end : ""]))
            apply(try productDecode(ReviewTopic.self, from: data))
            message = "已保存。"
        } catch {
            message = "保存失败。请检查时间格式，或刷新后重试。"
        }
    }
}

struct ScheduleFields: View {
    @Binding var first: Date
    @Binding var zone: String
    @Binding var recurrence: ReminderRecurrence

    var body: some View {
        DatePicker("首次提醒", selection: $first, in: Date()...)
            .environment(\.timeZone, TimeZone(identifier: zone) ?? .current)
            .accessibilityIdentifier("task.schedule.first")
        Picker("重复", selection: $recurrence) {
            ForEach(ReminderRecurrence.allCases) { Text($0.title).tag($0) }
        }.accessibilityIdentifier("task.schedule.recurrence")
        TextField("时区", text: $zone).textInputAutocapitalization(.never).autocorrectionDisabled()
            .accessibilityIdentifier("task.schedule.timeZone")
    }

    static func valid(first: Date, zone: String, recurrence: ReminderRecurrence) -> Bool {
        guard let timeZone = TimeZone(identifier: zone), first > .now else { return false }
        guard recurrence == .weekdays else { return true }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        return (2...6).contains(calendar.component(.weekday, from: first))
    }
}

struct ReminderForm: View {
    private enum Field: Hashable { case instruction, steps, timeZone }
    private enum Trigger: String, CaseIterable, Identifiable {
        case conditions, scheduled, workout, sleep
        var id: String { rawValue }
        var title: String {
            switch self {
            case .conditions: "步数或到家"
            case .scheduled: "按时间"
            case .workout: "训练结束"
            case .sleep: "主睡眠结束"
            }
        }
        var healthKind: String? {
            switch self {
            case .workout: "health.workout.completed"
            case .sleep: "health.sleep.completed"
            default: nil
            }
        }
    }

    private let identity: IdentityStore?
    private let chat: ConversationStore?
    private let didSave: () -> Void
    private let approve: (([String: Any]) async -> Bool)?
    @Environment(\.dismiss) private var dismiss
    @EnvironmentObject private var deviceRules: DeviceRules
    @FocusState private var focus: Field?
    @State private var conversation: UUID?
    @State private var newConversationID = UUID()
    @State private var name = ""
    @State private var trigger = Trigger.conditions
    @State private var workout = "any"
    @State private var first = Date.now.addingTimeInterval(3600)
    @State private var recurrence = ReminderRecurrence.once
    @State private var useSteps = true
    @State private var steps = 8000
    @State private var useHome = false
    @State private var expiry = Date().addingTimeInterval(86400)
    @State private var zone = TimeZone.current.identifier
    @State private var delay = 15
    @State private var attempt: (body: Data, key: UUID)?
    @State private var saving = false
    @State private var checking = false
    @State private var stepPreview: String?
    @State private var error: String?

    init(identity: IdentityStore, chat: ConversationStore, conversation: UUID?, didSave: @escaping () -> Void) {
        self.identity = identity
        self.chat = chat
        self.didSave = didSave
        self.approve = nil
        _conversation = State(initialValue: conversation)
    }

    init(approval: ProposedReminder, approve: @escaping ([String: Any]) async -> Bool) {
        identity = nil
        chat = nil
        didSave = {}
        self.approve = approve
        let conditions = approval.rule?.conditions ?? []
        let threshold = conditions.first { $0.kind == "health.daily_steps" }?.value
        _name = State(initialValue: approval.instruction)
        _useSteps = State(initialValue: threshold != nil)
        _steps = State(initialValue: Int(threshold ?? 8000))
        _useHome = State(initialValue: conditions.contains { $0.kind == "location.entered" })
        _expiry = State(initialValue: max(approval.expires, .now))
        _zone = State(initialValue: approval.timeZone)
        if let schedule = approval.schedule {
            _trigger = State(initialValue: .scheduled)
            _first = State(initialValue: schedule.first)
            _recurrence = State(initialValue: schedule.recurrence)
        } else if let leaf = conditions.first(where: { $0.kind == "health.workout.completed" }) {
            _trigger = State(initialValue: .workout)
            _workout = State(initialValue: leaf.activity ?? "any")
        } else if conditions.contains(where: { $0.kind == "health.sleep.completed" }) {
            _trigger = State(initialValue: .sleep)
        }
    }

    private var valid: Bool {
        guard !name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, name.utf8.count <= 8192,
              TimeZone(identifier: zone) != nil, expiry > .now else { return false }
        switch trigger {
        case .scheduled: return first < expiry && ScheduleFields.valid(first: first, zone: zone, recurrence: recurrence)
        case .workout, .sleep: return true
        case .conditions:
            return (useSteps || useHome) && (!useSteps || (1...100000).contains(steps)) && (!useHome || deviceRules.homeReady)
        }
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("什么时候提醒") {
                    if approve == nil {
                        Picker("触发方式", selection: $trigger) {
                            ForEach(Trigger.allCases) { Text($0.title).tag($0) }
                        }.accessibilityIdentifier("task.trigger")
                    }
                    switch trigger {
                    case .scheduled:
                        ScheduleFields(first: $first, zone: $zone, recurrence: $recurrence)
                        if recurrence == .weekdays && !ScheduleFields.valid(first: first, zone: zone, recurrence: recurrence) {
                            Text("首次提醒请选择未来的工作日。").font(.footnote).foregroundStyle(.secondary)
                        }
                    case .workout:
                        Picker("训练类型", selection: $workout) {
                            Text("所有训练").tag("any")
                            Text("跑步").tag("running")
                            Text("步行训练").tag("walking")
                            Text("骑行").tag("cycling")
                        }.accessibilityIdentifier("task.workout")
                    case .sleep:
                        Text("读取到已结束的主睡眠后提醒，每天最多一次。").foregroundStyle(.secondary)
                    case .conditions:
                        Toggle("当天步数", isOn: $useSteps)
                        if useSteps {
                            TextField("步数阈值", value: $steps, format: .number).keyboardType(.numberPad)
                                .focused($focus, equals: .steps)
                        }
                        Toggle("进入家附近", isOn: $useHome)
                        if useSteps && useHome { Text("两项条件在当天都满足时提醒。").font(.footnote) }
                    }
                }
                Section("想提醒你什么") {
                    TextField("提醒内容", text: $name, axis: .vertical).lineLimit(2...5)
                        .focused($focus, equals: .instruction)
                        .accessibilityIdentifier("task.instruction")
                }
                if let kind = trigger.healthKind {
                    Section("在这台 iPhone 上检查") {
                        Text("小皮在本机判断是否完成。").font(.footnote).foregroundStyle(.secondary)
                        Button("设置健康读取权限") { Task { await deviceRules.authorizeHealth(kind: kind) } }
                    }
                }
                if trigger == .conditions && (useSteps || useHome) {
                    Section("在这台 iPhone 上检查") {
                        if useSteps {
                            Text(stepPreview ?? "这条提醒需要读取当天累计步数。")
                                .font(.footnote).foregroundStyle(.secondary)
                            Button("设置步数权限") {
                                checking = true
                                Task {
                                    await deviceRules.authorizeHealth()
                                    stepPreview = await deviceRules.stepPreview(timeZone: zone)
                                    checking = false
                                }
                            }.disabled(checking)
                        }
                        if useHome {
                            Text(deviceRules.homeSetupStatus).font(.footnote).foregroundStyle(.secondary)
                            if !deviceRules.locationReady {
                                Button("设置定位权限") { deviceRules.authorizeLocation() }
                            }
                            Button("将当前位置设为家") { deviceRules.setHome() }.disabled(!deviceRules.locationReady)
                        }
                    }
                }
                Section("有效期") {
                    DatePicker("截止时间", selection: $expiry,
                               in: Date()...(Calendar.current.date(byAdding: .year, value: 1, to: Date()) ?? expiry))
                    if trigger != .scheduled {
                        DisclosureGroup("时间设置") {
                            TextField("时区", text: $zone).textInputAutocapitalization(.never).autocorrectionDisabled()
                                .focused($focus, equals: .timeZone)
                            if approve == nil && trigger == .conditions { Stepper("最多延迟 \(delay) 分钟", value: $delay, in: 1...1440) }
                        }
                    }
                }
                if let chat {
                    Section("提醒发到哪里") {
                        Picker("接收对话", selection: $conversation) {
                            Text("为提醒新建对话").tag(Optional<UUID>.none)
                            if let conversation, !chat.list.contains(where: { $0.id == conversation }) {
                                Text("当前对话").tag(Optional(conversation))
                            }
                            ForEach(chat.list) { item in
                                Text(item.title ?? "新对话").tag(Optional(item.id))
                            }
                        }
                        if chat.hasMoreConversations {
                            Button("加载更多对话") { Task { await chat.loadMoreConversations() } }
                                .disabled(chat.conversationListState.isLoading)
                        }
                    }
                }
                if let error { InlineNotice(text: error) }
            }
            .disabled(saving)
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle(approve == nil ? "创建提醒" : "确认提醒")
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(saving) }
                ToolbarItem(placement: .confirmationAction) {
                    Button(approve == nil ? "确认创建提醒" : "确认提醒") { Task { await save() } }
                        .disabled(saving || !valid).accessibilityIdentifier("task.create")
                }
                ToolbarItem(placement: .keyboard) { Button("完成") { focus = nil } }
            }
            .onChange(of: first) {
                if trigger == .scheduled && first >= expiry {
                    adjustExpiry(after: first, days: recurrence == .once ? 1 : 30)
                }
            }
            .onChange(of: recurrence) {
                if trigger == .scheduled && recurrence != .once && expiry.timeIntervalSince(first) < 86_400 {
                    adjustExpiry(after: first, days: 30)
                }
            }
            .task {
                if let chat { await chat.refreshList() }
            }
        }
        .interactiveDismissDisabled(saving)
    }

    private func adjustExpiry(after date: Date, days: Int) {
        guard let oneYear = Calendar.current.date(byAdding: .year, value: 1, to: .now),
              let newExpiry = Calendar.current.date(byAdding: .day, value: days, to: date) else { return }
        expiry = min(oneYear, newExpiry)
    }

    private func save() async {
        guard !saving, valid else { return }
        saving = true
        defer { saving = false }
        var payload: [String: Any] = ["instruction": name, "expires_at_ms": expiry.timeIntervalSince1970.milliseconds]
        if trigger == .scheduled {
            payload["schedule"] = ReminderSchedule.arguments(first: first, zone: zone, recurrence: recurrence)
        } else {
            var conditions: [[String: Any]] = []
            switch trigger {
            case .workout:
                conditions = [["id": "workout", "kind": "health.workout.completed", "activity": workout]]
            case .sleep:
                conditions = [["id": "sleep", "kind": "health.sleep.completed"]]
            case .conditions:
                if useSteps { conditions.append(["id":"steps","kind":"health.daily_steps","operator":"gte","value":steps]) }
                if useHome { conditions.append(["id":"home","kind":"location.entered","place_ref":"home"]) }
            case .scheduled: break
            }
            payload["rule"] = ["op":"all","window":["kind":trigger == .workout ? "completion" : "local_day","time_zone":zone],
                               "conditions":conditions,"emit":["kind":"once_per_window","on_new_subscription":trigger == .conditions ? "recheck" : "future_only"]]
        }
        if let approve {
            if await approve(payload) { dismiss() }
            else { error = "暂未确认提醒，请检查状态后重试。" }
            return
        }
        guard let identity, let chat, let device = identity.snapshot?.deviceID else { return }
        do {
            let target: UUID
            if let conversation { target = conversation }
            else {
                target = try await chat.createReminderConversation(newConversationID)
                conversation = target
            }
            payload["kind"] = trigger == .scheduled ? "scheduled" : "event"
            payload["goal_kind"] = "notify"
            payload["conversation_id"] = target.uuidString.lowercased()
            payload["origin_device_id"] = device.uuidString.lowercased()
            if trigger == .conditions { payload["max_delay_ms"] = delay * 60_000 }
            let body = try JSONSerialization.data(withJSONObject: payload, options: .sortedKeys)
            let key = attempt.flatMap { $0.body == body ? $0.key : nil } ?? UUID()
            attempt = (body, key)
            payload["idempotency_key"] = key.uuidString.lowercased()
            _ = try await identity.productRequest("POST", "v1/tasks", payload: productBody(payload), requestID: key)
            if trigger != .scheduled { Task { await deviceRules.activate() } }
            didSave()
            dismiss()
        } catch { self.error = productErrorText(error) }
    }
}

struct MessageLocator: Hashable {
    let conversation: UUID
    let message: UUID
}

struct MessageReceiptEntry: Codable, Identifiable {
    let messageId: UUID
    let messageVersion: Int64
    let stage: String
    let observedAtMs: Int64

    var id: String { messageId.uuidString + ":" + String(messageVersion) + ":" + stage }
}

@MainActor
final class PresentationOutbox {
    private let identity: IdentityStore
    private let path: URL
    private var pending: [MessageReceiptEntry]
    private var completed: [String]
    private var uploading = false

    private struct Ledger: Codable {
        let pending: [MessageReceiptEntry]
        let completed: [String]
    }

    init(identity: IdentityStore, account: UUID) {
        self.identity = identity
        path = identity.localProductDirectory(account).appendingPathComponent("presentation.json")
        let saved = (try? Data(contentsOf: path)).flatMap { try? JSONDecoder().decode(Ledger.self, from: $0) }
        pending = saved?.pending ?? []
        completed = saved?.completed ?? []
    }

    private func save(_ pending: [MessageReceiptEntry], completed: [String]) throws {
        try FileManager.default.createDirectory(at: path.deletingLastPathComponent(), withIntermediateDirectories: true)
        try JSONEncoder().encode(Ledger(pending: pending, completed: completed))
            .write(to: path, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        self.pending = pending
        self.completed = completed
    }

    func record(_ items: [MessageReceiptEntry]) {
        var keys = Set(completed + pending.map { $0.id })
        let additions = items.filter { keys.insert($0.id).inserted }
        if !additions.isEmpty { try? save(pending + additions, completed: completed) }
    }

    func flush() async {
        guard !uploading, let device = identity.snapshot?.deviceID, !pending.isEmpty else { return }
        uploading = true
        defer { uploading = false }
        struct Reply: Decodable {
            let id: UUID
            let status: String
            let retryable: Bool
        }
        guard let first = pending.first else { return }
        let batch = Array(pending.filter { $0.stage == first.stage && $0.messageVersion == first.messageVersion }.prefix(32))
        do {
            let encoder = JSONEncoder()
            encoder.keyEncodingStrategy = .convertToSnakeCase
            let data = try await identity.productRequest("POST", "v1/devices/" + device.uuidString.lowercased() + "/message-receipts",
                                                         payload: encoder.encode(batch), device: true)
            let ack = try productDecode([Reply].self, from: data)
            let accepted = Set(ack.filter { $0.status == "accepted" || $0.status == "duplicate" || ($0.status == "rejected" && !$0.retryable) }.map { $0.id })
            let done = Set(batch.filter { accepted.contains($0.messageId) }.map { $0.id })
            try save(pending.filter { !done.contains($0.id) }, completed: Array((completed + done.sorted()).suffix(4096)))
        } catch { /* Retain pending observations for the next synchronization. */ }
    }
}
