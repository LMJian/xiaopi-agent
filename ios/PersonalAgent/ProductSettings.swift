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
    var confirmed: Bool { status == "active" && origin == "user_explicit" }

    func isAffected(by change: SourceInvalidation) -> Bool {
        if change.memory == id { return true }
        guard let conversation = change.conversation else { return false }
        let prefix = "v1/conversations/\(conversation.uuidString.lowercased())/messages/"
        return sourceRefs.contains { $0.hasPrefix(prefix) }
    }

    // Labels group the user's own words for display only.
    var topic: String {
        for (name, words) in Self.topics where words.contains(where: { content.localizedStandardContains($0) }) { return name }
        return "其他偏好"
    }
    private static let topics = [
        ("表达与沟通", ["回复", "语言", "简洁", "回答", "要点", "称呼", "reply", "answer"]),
        ("运动与作息", ["健身", "跑步", "运动", "步数", "睡觉", "早起", "睡眠", "exercise", "sleep"]),
        ("饮食", ["饮食", "口味", "早餐", "午餐", "晚餐", "咖啡", "coffee", "food"]),
        ("日程与提醒", ["提醒", "日历", "日程", "工作日", "周末", "会议", "remind", "calendar"])
    ]
}
private struct MemoryPage: Decodable { let items: [MemoryItem]; let nextCursor: String? }

struct MemoryPanel: View {
    let identity: IdentityStore
    var chat: ConversationStore? = nil
    @State private var items: [MemoryItem] = []
    @State private var profile = false
    @State private var search = ""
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

    private var matches: [MemoryItem] {
        let topic = search.trimmingCharacters(in: .whitespacesAndNewlines)
        let scope = profile ? items.filter(\.confirmed) : items
        return topic.isEmpty ? scope : scope.filter {
            $0.content.localizedStandardContains(topic) || (profile && $0.topic.localizedStandardContains(topic))
        }
    }

    private func startEdit(_ item: MemoryItem) {
        text = item.content
        key = UUID()
        editConflict = false
        edit = item
    }

    private func profileTopics(_ visible: [MemoryItem]) -> some View {
        let groups = Dictionary(grouping: visible, by: \.topic)
        return ForEach(groups.keys.sorted(), id: \.self) { name in
            AppCard {
                Text(name).font(.headline).accessibilityAddTraits(.isHeader)
                ForEach(groups[name] ?? []) { item in
                    Divider()
                    Text(item.content).textSelection(.enabled)
                    CardActions {
                        Button("纠正") { startEdit(item) }
                            .accessibilityLabel("纠正，\(item.content.prefix(40))")
                        if chat != nil {
                            Button("查看来源") { source = item }
                                .accessibilityLabel("查看来源，\(item.content.prefix(40))")
                        }
                    }.font(.subheadline)
                }
            }
        }
    }

    @ViewBuilder private func allMemories(_ visible: [MemoryItem]) -> some View {
        if let account = identity.snapshot?.userID {
            NavigationLink("导出全部已确认记忆") { MemoryExportView(identity: identity, account: account, memoryIDs: []) }
            if !exportSelection.isEmpty {
                NavigationLink("导出已选（\(exportSelection.count)条）") {
                    MemoryExportView(identity: identity, account: account, memoryIDs: Array(exportSelection).sorted { $0.uuidString < $1.uuidString })
                }
            }
        }
        ForEach(visible) { item in
            AppCard {
                Text(item.content).foregroundStyle(.primary).textSelection(.enabled)
                StatusPill(text: item.status == "candidate" ? "待你确认" : "已生效",
                           symbol: item.status == "candidate" ? "questionmark.circle" : "checkmark.circle",
                           tint: item.status == "candidate" ? .secondary : .green)
                if item.confirmed {
                    Toggle("选入导出", isOn: Binding(get: { exportSelection.contains(item.id) }, set: { selected in
                        if selected { exportSelection.insert(item.id) } else { exportSelection.remove(item.id) }
                    })).font(.caption)
                }
                Divider()
                CardActions {
                    Button(item.status == "candidate" ? "查看并确认" : "编辑") { startEdit(item) }
                    if chat != nil { Button("查看来源") { source = item } }
                    Button(role: .destructive) { key = UUID(); delete = item } label: {
                        Label("删除", systemImage: "trash").foregroundStyle(Color.primary)
                    }.tint(.red)
                }.font(.subheadline)
            }
        }
    }

    var body: some View {
        let visible = matches
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "小皮记住的事", subtitle: "只有你确认的偏好，才会用于之后的对话。")
                Picker("记忆视图", selection: $profile) {
                    Text("全部记忆").tag(false)
                    Text("个人画像").tag(true)
                }.pickerStyle(.segmented)
                if profile {
                    Text("按主题整理你已确认的偏好。分组只在本机显示。")
                        .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                    profileTopics(visible)
                } else {
                    allMemories(visible)
                }
                if items.isEmpty && !loading && error == nil {
                    AppEmptyState(title: "从你的偏好开始", explanation: "告诉小皮你喜欢怎样的安排，候选偏好会在这里等你确认。", symbol: "brain")
                } else if !items.isEmpty && visible.isEmpty {
                    Text(cursor == nil ? "没有找到相关偏好。" : "已加载的记忆中没有相关偏好，可继续加载。")
                        .foregroundStyle(AppStyle.secondaryText)
                }
                if loading { ProgressView().frame(maxWidth: .infinity) }
                if cursor != nil { Button("加载更多记忆") { Task { await load(more: true) } } }
                if let error { InlineNotice(text: error) }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("记忆").navigationBarTitleDisplayMode(.inline)
        .searchable(text: $search, placement: .navigationBarDrawer(displayMode: .always), prompt: "按主题查找已加载的偏好")
        .task(id: scene) { if scene == .active { await load() } }
        .onChange(of: scene) { _, phase in if phase != .active { generation = UUID(); loading = false } }
        .onReceive(NotificationCenter.default.publisher(for: .xiaopiSourcesChanged)) { note in
            guard let change = note.object as? SourceInvalidation, change.account == identity.snapshot?.userID,
                  change.conversation != nil || (!saving && change.memory != nil) else { return }
            generation = UUID()
            loading = false
            var invalid = Set(items.lazy.filter { $0.isAffected(by: change) }.map(\.id))
            if let id = change.memory { invalid.insert(id) }
            exportSelection.subtract(invalid)
            items.removeAll { invalid.contains($0.id) }
            if edit?.isAffected(by: change) == true {
                edit = nil
                text = ""
            }
            if delete?.isAffected(by: change) == true { delete = nil }
            if scene == .active { Task { await load() } }
        }
        .refreshable { await load() }
        .sheet(isPresented: Binding(get: { edit != nil }, set: { if !$0 { edit = nil } })) {
            if let item = edit {
                NavigationStack {
                    Form {
                        if item.confirmed {
                            Section("修改前") { Text(item.content).foregroundStyle(AppStyle.secondaryText) }
                        }
                        Section(item.confirmed ? "修改后" : "偏好内容") {
                            TextEditor(text: $text).frame(minHeight: 130)
                                .accessibilityIdentifier("memory.content")
                                .disabled(saving)
                        }
                        Section {
                            Button(item.status == "candidate" ? "确认并启用" : "保存修改") {
                                let content = text
                                Task { if await mutate(item, content: content) { edit = nil } }
                            }
                            .disabled(saving || editConflict || text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                            if let error { Text(error).foregroundStyle(AppStyle.secondaryText) }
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
                exportSelection.formIntersection(items.lazy.filter(\.confirmed).map(\.id))
            }
            error = nil
        } catch { if generation == request { self.error = productErrorText(error) } }
    }

    private func mutate(_ item: MemoryItem, content: String?) async -> Bool {
        guard !saving, let account = identity.snapshot?.userID else { return false }
        saving = true
        defer { saving = false }
        do {
            var body: [String: Any] = ["expected_version":item.version,"idempotency_key":key.uuidString.lowercased()]
            if let content { body["content"] = content }
            _ = try await identity.productRequest(content == nil ? "DELETE" : "PATCH", "v1/memories/" + item.id.uuidString.lowercased(),
                                                 payload: productBody(body), requestID: key)
            guard identity.snapshot?.userID == account else { return false }
            if content == nil { exportSelection.remove(item.id) }
            items.removeAll { $0.id == item.id }
            generation = UUID()
            loading = false
            source = nil
            NotificationCenter.default.post(name: .xiaopiSourcesChanged, object: SourceInvalidation(account: account, memory: item.id, conversation: nil))
            await load()
            return true
        } catch {
            guard identity.snapshot?.userID == account else { return false }
            let message = productErrorText(error)
            if (error as? IdentityError)?.status == 409 {
                items.removeAll { $0.id == item.id }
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
                Text("来源记录形成过程，当前内容以最新确认版本为准。")
                    .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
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
                            } else { Text("原始来源当前不可访问。").foregroundStyle(AppStyle.secondaryText) }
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
                  memory.isAffected(by: change) else { return }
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

// Both views are live permission checks. Drop the response when the view is covered
// or the app leaves the foreground, and reject any older request still in flight.
private struct LiveDetailForm<Value: Decodable, Content: View>: View {
    let identity: IdentityStore
    let path: String
    @ViewBuilder let content: (Value) -> Content
    @Environment(\.scenePhase) private var scene
    @State private var generation = UUID()
    @State private var value: Value?
    @State private var failure: String?

    var body: some View {
        Form {
            if let value {
                content(value)
            } else if let failure {
                Text(failure)
                Button("重试") { Task { await load() } }
            } else {
                ProgressView("正在核对授权…")
            }
        }
        .task(id: scene) { if scene == .active { await load() } else { clear() } }
        .onDisappear { clear() }
        .refreshable { await load() }
    }

    private func clear() {
        generation = UUID()
        value = nil
        failure = nil
    }

    private func load() async {
        clear()
        guard let account = identity.snapshot?.userID, scene == .active else { return }
        let request = generation
        do {
            let data = try await identity.productRequest("GET", path)
            guard !Task.isCancelled, request == generation, identity.snapshot?.userID == account else { return }
            value = try productDecode(Value.self, from: data)
        } catch {
            guard !Task.isCancelled, request == generation, identity.snapshot?.userID == account else { return }
            failure = (error as? IdentityError)?.status == 404 ? "来源或授权已变化，当前无法追溯。" : productErrorText(error)
        }
    }
}

private struct MemoryReferences: Decodable {
    struct Item: Decodable {
        let memoryId: UUID
        let memoryVersion: Int64
        let content: String
    }
    let items: [Item]
    let hasUnavailable: Bool
}

struct MemoryReferencesView: View {
    let identity: IdentityStore
    let chat: ConversationStore
    let conversation: UUID
    let message: UUID
    @State private var revision = UUID()

    var body: some View {
        let path = "v1/conversations/\(conversation.uuidString.lowercased())/messages/\(message.uuidString.lowercased())/memory-references"
        LiveDetailForm(identity: identity, path: path) { (references: MemoryReferences) in
            Section {
                ForEach(references.items, id: \.memoryId) { item in
                    VStack(alignment: .leading, spacing: 6) {
                        Text(verbatim: item.content)
                        Text("版本 \(item.memoryVersion)").font(.caption).foregroundStyle(AppStyle.secondaryText)
                    }
                }
                if references.hasUnavailable {
                    Text("部分偏好、来源或授权已变化，无法显示当时的内容。")
                        .accessibilityIdentifier("memory.references.unavailable")
                } else if references.items.isEmpty {
                    Text("这条消息没有可追溯的偏好记录。")
                        .accessibilityIdentifier("memory.references.empty")
                }
            } footer: {
                Text("这里只列出生成这条消息时提供给小皮的偏好，无法确定每条偏好对结果的影响。")
            }
        }
        .id(path + revision.uuidString)
        .navigationTitle("本次提供的偏好").navigationBarTitleDisplayMode(.inline)
        .toolbar { NavigationLink("管理偏好") { MemoryPanel(identity: identity, chat: chat) } }
        .onReceive(NotificationCenter.default.publisher(for: .xiaopiSourcesChanged)) { note in
            guard let change = note.object as? SourceInvalidation, change.account == identity.snapshot?.userID else { return }
            revision = UUID()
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

private struct TopicPreview: Decodable {
    let reason: String
    let completedTaskCount: Int
    let preferenceCount: Int
    let nextDueAtMs: Int64?
    let cooldownUntilMs: Int64?

    var explanation: String {
        switch reason {
        case "quiet_hours": "现在是静默时段，暂不发送建议。"
        case "cooldown": "距离上次建议还没到最短间隔。"
        case "in_progress": "已有一次任务回顾正在进行。"
        case "no_evidence": "授权范围内暂时没有可回顾的内容。"
        case "duplicate": "这些内容近期已回顾过，不会重复发送。"
        case "model_unavailable": "生成建议的服务暂时不可用。"
        case "eligible": "目前符合回顾条件，正式检查时会再次核对。"
        default: "当前无法判断是否符合回顾条件。"
        }
    }
}

private struct TopicPreviewView: View {
    let identity: IdentityStore

    var body: some View {
        LiveDetailForm(identity: identity, path: "v1/proactive-topics/task-review/preview") { (preview: TopicPreview) in
            if preview.reason == "disabled" {
                Section("任务回顾未启用") {
                    Text("示例：完成了两项任务，可以回顾哪一项最有帮助。")
                        .accessibilityIdentifier("topic.preview.example")
                    Text("这是虚构示例，没有读取你的任务或偏好。").foregroundStyle(AppStyle.secondaryText)
                }
            } else {
                Section("按已保存的规则检查") {
                    Text(preview.explanation).accessibilityIdentifier("topic.preview.reason")
                    if let next = preview.nextDueAtMs { time("计划下次检查", next) }
                    if let until = preview.cooldownUntilMs { time("最短间隔结束", until) }
                }
                Section("本次入选") {
                    Text("已完成任务 \(preview.completedTaskCount) 项")
                    Text("已确认偏好 \(preview.preferenceCount) 条")
                }
            }
            Section {
                Text("试运行只检查已保存的规则，不生成或发送建议，也不会改变检查时间。")
                    .font(.footnote).foregroundStyle(AppStyle.secondaryText)
            }
        }
        .navigationTitle("任务回顾试运行").navigationBarTitleDisplayMode(.inline)
    }

    private func time(_ label: String, _ milliseconds: Int64) -> some View {
        let date = Date(timeIntervalSince1970: Double(milliseconds) / 1000)
        return LabeledContent(label, value: date.formatted(date: .abbreviated, time: .shortened))
    }
}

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
            if let message { Text(message).foregroundStyle(AppStyle.secondaryText) }
            NavigationLink("试运行已保存的规则") { TopicPreviewView(identity: identity) }
                .accessibilityIdentifier("topic.preview")
        }
        .disabled(version == nil || saving)
        .navigationTitle("主动建议")
        .task { if version == nil { await load() } }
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
        message = nil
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
            // System notification queries can outlive the settings request.
            Task { await ApprovalFollowup.reconcile(identity) }
        } catch {
            message = "保存失败。请检查时间格式，或刷新后重试。"
        }
    }
}

struct ScheduleFields: View {
    @ScaledMetric(relativeTo: .body) private var dayWidth: CGFloat = 76
    @Binding var first: Date
    @Binding var zone: String
    @Binding var recurrence: ReminderRecurrence
    @Binding var weekDays: Set<Int>
    let expiry: Date

    var body: some View {
        DatePicker("首次提醒", selection: $first, in: Date()...)
            .environment(\.timeZone, TimeZone(identifier: zone) ?? .current)
            .accessibilityIdentifier("task.schedule.first")
        Picker("重复", selection: $recurrence) {
            ForEach(ReminderRecurrence.allCases) { Text($0.title).tag($0) }
        }.accessibilityIdentifier("task.schedule.recurrence")
        if recurrence == .weekly {
            LazyVGrid(columns: [GridItem(.adaptive(minimum: dayWidth))], spacing: 10) {
                ForEach(1...7, id: \.self) { day in
                    let selected = weekDays.contains(day)
                    let title = "周" + ReminderSchedule.dayNames[day - 1]
                    Button {
                        if !weekDays.insert(day).inserted { weekDays.remove(day) }
                    } label: {
                        HStack(spacing: 4) {
                            Image(systemName: selected ? "checkmark.circle.fill" : "circle")
                            Text(title)
                        }
                        .foregroundStyle(selected ? Color(uiColor: .systemBackground) : .primary)
                        .frame(maxWidth: .infinity, minHeight: 44)
                        .background(selected ? AppStyle.actionFill : AppStyle.background, in: RoundedRectangle(cornerRadius: 12))
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(title)
                    .accessibilityAddTraits(selected ? .isSelected : [])
                    .accessibilityIdentifier("task.schedule.day.\(day)")
                }
            }
        }
        LabeledContent("时区") {
            TextField("时区", text: $zone)
                .textInputAutocapitalization(.never).autocorrectionDisabled()
                .multilineTextAlignment(.trailing)
                .accessibilityIdentifier("task.schedule.timeZone")
        }
        if recurrence == .weekly {
            if !Self.valid(first: first, zone: zone, recurrence: recurrence, weekDays: weekDays) {
                Text("请至少选择一天，并让首次提醒落在选中的星期。").font(.footnote).foregroundStyle(AppStyle.secondaryText)
            } else {
                Text(preview).font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                    .accessibilityIdentifier("task.schedule.preview")
            }
        } else if recurrence == .weekdays && !Self.valid(first: first, zone: zone, recurrence: recurrence, weekDays: weekDays) {
            Text("首次提醒请选择未来的工作日。").font(.footnote).foregroundStyle(AppStyle.secondaryText)
        }
    }

    private static func weekday(_ date: Date, in calendar: Calendar) -> Int {
        (calendar.component(.weekday, from: date) + 5) % 7 + 1
    }

    static func valid(first: Date, zone: String, recurrence: ReminderRecurrence, weekDays: Set<Int>) -> Bool {
        guard let timeZone = TimeZone(identifier: zone), first > .now else { return false }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        let day = weekday(first, in: calendar)
        switch recurrence {
        case .weekly: return weekDays.contains(day)
        case .weekdays: return day <= 5
        default: return true
        }
    }

    private var preview: String {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: zone) ?? .current
        let clock = calendar.dateComponents([.hour, .minute, .second], from: first)
        guard first < expiry else { return "请将截止时间设在首次提醒之后。" }
        let style = Date.FormatStyle(date: .abbreviated, time: .shortened, timeZone: calendar.timeZone)
        // The first instant is explicit, including when the user chose the later hour in a DST overlap.
        var dates = [first.formatted(style)]
        let start = calendar.startOfDay(for: first)
        // A missing local hour may skip a whole week for a single selected weekday.
        for offset in 1...21 {
            guard let day = calendar.date(byAdding: .day, value: offset, to: start), day < expiry else { break }
            guard weekDays.contains(Self.weekday(day, in: calendar)),
                  let time = calendar.date(bySettingHour: clock.hour ?? 0, minute: clock.minute ?? 0, second: clock.second ?? 0,
                                           of: day, matchingPolicy: .strict, repeatedTimePolicy: .first),
                  calendar.isDate(time, inSameDayAs: day), time < expiry else { continue }
            dates.append(time.formatted(style))
            if dates.count == 3 { break }
        }
        return "接下来 \(dates.count) 次提醒\n" + dates.joined(separator: "\n")
    }
}

struct GoalReminderDraft: Identifiable {
    let id: UUID
    let version: Int64
    let title: String
}

private struct ReminderDestination: View {
    @ObservedObject var chat: ConversationStore
    @Binding var conversation: UUID?

    var body: some View {
        Section("提醒发到哪里") {
            Picker("接收对话", selection: $conversation) {
                Text("为提醒新建对话").tag(Optional<UUID>.none)
                if let conversation, !chat.list.contains(where: { $0.id == conversation }) {
                    Text("当前对话").tag(Optional(conversation))
                }
                ForEach(chat.list.filter { $0.digestSourceCount == nil }) { item in
                    Text(item.title ?? "新对话").tag(Optional(item.id))
                }
            }
            if chat.hasMoreConversations {
                Button("加载更多对话") { Task { await chat.loadMoreConversations() } }
                    .disabled(chat.conversationListState.isLoading)
            }
        }
        .onChange(of: chat.list.first(where: { $0.id == conversation })?.digestSourceCount) { _, count in
            if count != nil { conversation = nil }
        }
        .task { await chat.refreshList() }
    }
}

struct ReminderForm: View {
    private enum Field: Hashable { case instruction, steps, timeZone }
    private enum Trigger: String, CaseIterable, Identifiable {
        case conditions, scheduled, departure, workout, sleep
        var id: String { rawValue }
        var title: String {
            switch self {
            case .conditions: "步数或到家"
            case .scheduled: "按时间"
            case .departure: "离开地点"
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
    private let suggestedBy: GoalReminderDraft?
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
    @State private var weekDays = Set<Int>()
    @State private var departure = ReminderPlace.home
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

    init(identity: IdentityStore, chat: ConversationStore, conversation: UUID?, suggestedBy: GoalReminderDraft? = nil,
         didSave: @escaping () -> Void = {}) {
        self.identity = identity
        self.chat = chat
        self.suggestedBy = suggestedBy
        self.didSave = didSave
        self.approve = nil
        let isDigest = (chat.selected == conversation && chat.state.digestSourceCount != nil)
            || chat.list.contains { $0.id == conversation && $0.digestSourceCount != nil }
        _conversation = State(initialValue: isDigest ? nil : conversation)
        if let suggestedBy {
            _trigger = State(initialValue: .scheduled)
            _name = State(initialValue: "继续推进「\(suggestedBy.title)」")
        }
    }

    init(approval: ProposedReminder, approve: @escaping ([String: Any]) async -> Bool) {
        identity = nil
        chat = nil
        suggestedBy = nil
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
            _weekDays = State(initialValue: Set(schedule.weekDays ?? []))
        } else if let leaf = conditions.first(where: { $0.kind == "location.exited" }), let place = leaf.place {
            _trigger = State(initialValue: .departure)
            _departure = State(initialValue: place)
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
        case .scheduled: return first < expiry && ScheduleFields.valid(first: first, zone: zone, recurrence: recurrence, weekDays: weekDays)
        case .departure: return deviceRules.hasLocation(for: departure)
        case .workout, .sleep: return true
        case .conditions:
            return (useSteps || useHome) && (!useSteps || (1...100000).contains(steps)) && (!useHome || deviceRules.hasLocation(for: .home))
        }
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("什么时候提醒") {
                    if suggestedBy != nil {
                        Text("选择提醒时间，确认后才会创建。提醒独立保留，不会自动关联目标。")
                            .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                    } else if approve == nil {
                        Picker("触发方式", selection: $trigger) {
                            ForEach(Trigger.allCases) { Text($0.title).tag($0) }
                        }.accessibilityIdentifier("task.trigger")
                    }
                    switch trigger {
                    case .scheduled:
                        ScheduleFields(first: $first, zone: $zone, recurrence: $recurrence, weekDays: $weekDays, expiry: expiry)
                    case .departure:
                        Picker("离开哪里", selection: $departure) {
                            Text("家").tag(ReminderPlace.home)
                            Text("公司").tag(ReminderPlace.work)
                        }.accessibilityIdentifier("task.departure.place")
                        Text("离开选定地点附近时提醒，同一条提醒在 10 分钟内只触发一次。")
                            .font(.footnote).foregroundStyle(AppStyle.secondaryText)
                    case .workout:
                        Picker("训练类型", selection: $workout) {
                            Text("所有训练").tag("any")
                            Text("跑步").tag("running")
                            Text("步行训练").tag("walking")
                            Text("骑行").tag("cycling")
                        }.accessibilityIdentifier("task.workout")
                    case .sleep:
                        Text("读取到已结束的主睡眠后提醒，每天最多一次。").foregroundStyle(AppStyle.secondaryText)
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
                        Text("小皮在本机判断是否完成。").font(.footnote).foregroundStyle(AppStyle.secondaryText)
                        Button("设置健康读取权限") { Task { await deviceRules.authorizeHealth(kind: kind) } }
                    }
                }
                if trigger == .departure {
                    Section("在这台 iPhone 上设置") {
                        PlaceSetup(deviceRules: deviceRules, place: departure)
                    }
                }
                if trigger == .conditions && (useSteps || useHome) {
                    Section("在这台 iPhone 上检查") {
                        if useSteps {
                            Text(stepPreview ?? "这条提醒需要读取当天累计步数。")
                                .font(.footnote).foregroundStyle(AppStyle.secondaryText)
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
                            PlaceSetup(deviceRules: deviceRules, place: .home)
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
                    ReminderDestination(chat: chat, conversation: $conversation)
                }
                if let error { InlineNotice(text: error) }
            }
            .disabled(saving)
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle(approve == nil ? "创建提醒" : "确认提醒")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(saving) }
                ToolbarItem(placement: .confirmationAction) {
                    Button(approve == nil ? "确认创建提醒" : "确认提醒") { Task { await save() } }
                        .disabled(saving || !valid).accessibilityIdentifier("task.create")
                }
            }
            .safeAreaInset(edge: .bottom, spacing: 0) {
                if focus != nil { KeyboardDoneBar { focus = nil } }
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
            payload["schedule"] = ReminderSchedule.arguments(first: first, zone: zone, recurrence: recurrence, weekDays: weekDays)
        } else {
            var conditions: [[String: Any]] = []
            switch trigger {
            case .workout:
                conditions = [["id": "workout", "kind": "health.workout.completed", "activity": workout]]
            case .sleep:
                conditions = [["id": "sleep", "kind": "health.sleep.completed"]]
            case .departure:
                conditions = [["id": "leave", "kind": "location.exited", "place_ref": departure.rawValue]]
            case .conditions:
                if useSteps { conditions.append(["id":"steps","kind":"health.daily_steps","operator":"gte","value":steps]) }
                if useHome { conditions.append(["id":"home","kind":"location.entered","place_ref":"home"]) }
            case .scheduled: break
            }
            payload["rule"] = ["op":"all","window":["kind":trigger == .workout || trigger == .departure ? "completion" : "local_day","time_zone":zone],
                               "conditions":conditions,"emit":["kind":"once_per_window","on_new_subscription":trigger == .conditions ? "recheck" : "future_only"]]
        }
        if let approve {
            guard await approve(payload) else {
                error = "暂未确认提醒，请检查状态后重试。"
                return
            }
        } else {
            guard await create(payload) else { return }
        }
        if trigger != .scheduled { Task { await deviceRules.activate() } }
        didSave()
        dismiss()
    }

    private func create(_ reminder: [String: Any]) async -> Bool {
        guard let identity, let chat, let device = identity.snapshot?.deviceID else { return false }
        var payload = reminder
        do {
            let target: UUID
            if let conversation { target = conversation }
            else {
                target = try await chat.createReminderConversation(newConversationID)
                conversation = target
            }
            payload["kind"] = trigger == .scheduled ? "scheduled" : "event"
            payload["goal_kind"] = "notify"
            if let suggestedBy {
                payload["suggested_by_goal"] = ["goal_id": suggestedBy.id.uuidString.lowercased(),
                                                "expected_version": suggestedBy.version] as [String: Any]
            }
            payload["conversation_id"] = target.uuidString.lowercased()
            payload["origin_device_id"] = device.uuidString.lowercased()
            if trigger == .conditions { payload["max_delay_ms"] = delay * 60_000 }
            let body = try JSONSerialization.data(withJSONObject: payload, options: .sortedKeys)
            let key = attempt.flatMap { $0.body == body ? $0.key : nil } ?? UUID()
            attempt = (body, key)
            payload["idempotency_key"] = key.uuidString.lowercased()
            _ = try await identity.productRequest("POST", "v1/tasks", payload: productBody(payload), requestID: key)
            return true
        } catch {
            if suggestedBy != nil, (error as? IdentityError)?.status == 409 {
                self.error = "目标状态可能已变化，请关闭草稿，刷新目标后重试。"
            } else { self.error = productErrorText(error) }
            return false
        }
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
