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
                        if item.status == "active" && item.origin == "user_explicit" {
                            Toggle("选入导出", isOn: Binding(get: { exportSelection.contains(item.id) }, set: { selected in
                                if selected { exportSelection.insert(item.id) } else { exportSelection.remove(item.id) }
                            })).font(.caption)
                        }
                        Divider()
                        HStack {
                            Button(item.status == "candidate" ? "查看并确认" : "编辑") {
                                text = item.content
                                key = UUID()
                                editConflict = false
                                edit = item
                            }
                            if chat != nil { Button("查看来源") { source = item } }
                            Spacer()
                            Button("删除", role: .destructive) { key = UUID(); delete = item }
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
                        Text("版本 \(snapshot.memoryVersion)").font(.caption).foregroundStyle(.secondary)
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

struct EventTaskForm: View {
    let identity: IdentityStore
    let conversation: UUID
    let didSave: () -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var useSteps = true
    @State private var steps = 8000
    @State private var useHome = false
    @State private var expiry = Date().addingTimeInterval(86400)
    @State private var zone = TimeZone.current.identifier
    @State private var delay = 15
    @State private var key = UUID()
    @State private var saving = false
    @State private var error: String?

    private var valid: Bool {
        !name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && (useSteps || useHome) &&
            (!useSteps || (1...100000).contains(steps)) && TimeZone(identifier: zone) != nil && expiry > Date()
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("想提醒你什么") {
                    TextField("提醒内容", text: $name, axis: .vertical).lineLimit(2...5)
                        .accessibilityIdentifier("task.instruction")
                }
                Section("当天同时满足") {
                    Toggle("当天步数", isOn: $useSteps)
                    if useSteps { TextField("步数阈值", value: $steps, format: .number).keyboardType(.numberPad) }
                    Toggle("进入家附近", isOn: $useHome)
                    if useHome {
                        Text("请先在「我的 → 健康与定位」设置家附近位置，并允许需要的系统权限。")
                            .font(.footnote).foregroundStyle(.secondary)
                    }
                    TextField("时区", text: $zone).textInputAutocapitalization(.never).autocorrectionDisabled()
                }
                Section("有效范围") {
                    DatePicker("截止时间", selection: $expiry,
                               in: Date()...(Calendar.current.date(byAdding: .year, value: 1, to: Date()) ?? expiry))
                    Stepper("允许迟到 \(delay) 分钟", value: $delay, in: 1...1440)
                    Text("有效期内满足所选条件后提醒一次，结果保存在归属对话中。")
                        .font(.footnote).foregroundStyle(.secondary)
                }
                Button("确认创建提醒") { Task { await save() } }
                    .disabled(saving || !valid).accessibilityIdentifier("task.create")
                if let error { Text(error).foregroundStyle(.secondary) }
            }
            .disabled(saving)
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle("创建条件提醒").navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(saving) } }
            .onChange(of: name) { key = UUID() }
            .onChange(of: useSteps) { key = UUID() }
            .onChange(of: steps) { key = UUID() }
            .onChange(of: useHome) { key = UUID() }
            .onChange(of: expiry) { key = UUID() }
            .onChange(of: zone) { key = UUID() }
            .onChange(of: delay) { key = UUID() }
        }
        .interactiveDismissDisabled(saving)
    }

    private func save() async {
        guard !saving, valid, let device = identity.snapshot?.deviceID else { return }
        saving = true
        defer { saving = false }
        var conditions: [[String: Any]] = []
        if useSteps { conditions.append(["id":"steps","kind":"health.daily_steps","operator":"gte","value":steps]) }
        if useHome { conditions.append(["id":"home","kind":"location.entered","place_ref":"home"]) }
        do {
            _ = try await identity.productRequest("POST", "v1/tasks", payload: productBody([
                "kind":"event","goal_kind":"notify","instruction":name,"conversation_id":conversation.uuidString.lowercased(),
                "origin_device_id":device.uuidString.lowercased(),"expires_at_ms":Int64(expiry.timeIntervalSince1970 * 1000),
                "max_delay_ms":delay * 60000,"idempotency_key":key.uuidString.lowercased(),
                "rule":["op":"all","window":["kind":"local_day","time_zone":zone],"conditions":conditions,
                        "emit":["kind":"once_per_window","on_new_subscription":"recheck"]]
            ]), requestID: key)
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
