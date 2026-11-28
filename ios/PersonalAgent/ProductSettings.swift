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
    @State private var items: [MemoryItem] = []
    @State private var edit: MemoryItem?
    @State private var delete: MemoryItem?
    @State private var text = ""
    @State private var error: String?

    var body: some View {
        List {
            ForEach(items) { item in
                Button {
                    text = item.content
                    edit = item
                } label: {
                    VStack(alignment: .leading) {
                        Text(item.content).foregroundStyle(.primary)
                        Text(item.status == "candidate" ? "待确认" : "已生效").font(.caption)
                        if let source = item.sourceRefs.first {
                            Text("来源消息 " + String(source.split(separator: "/").last?.prefix(8) ?? "")).font(.caption)
                        }
                    }
                }
                .swipeActions { Button("删除", role: .destructive) { delete = item } }
            }
            if items.isEmpty && error == nil { Text("暂无记忆").foregroundStyle(.secondary) }
            if let error { Text(error).foregroundStyle(.secondary) }
        }
        .navigationTitle("记忆")
        .task { await load() }
        .refreshable { await load() }
        .alert("编辑记忆", isPresented: Binding(get: { edit != nil }, set: { if !$0 { edit = nil } }), presenting: edit) { item in
            TextField("记忆内容", text: $text)
            Button("保存并启用") { let content = text; Task { await mutate(item, content: content) } }
            Button("取消", role: .cancel) {}
        }
        .confirmationDialog("删除这条记忆？", isPresented: Binding(get: { delete != nil }, set: { if !$0 { delete = nil } }), presenting: delete) { item in
            Button("删除", role: .destructive) { Task { await mutate(item, content: nil) } }
        } message: { _ in
            Text("原对话和你确认过的任务会保留。")
        }
    }

    private func load() async {
        do {
            var cursor: String?
            var result: [MemoryItem] = []
            repeat {
                let data = try await identity.productRequest("GET", "v1/memories" + (cursor.map { "?cursor=" + $0 } ?? ""))
                let page = try productDecode(MemoryPage.self, from: data)
                result.append(contentsOf: page.items)
                cursor = page.nextCursor
            } while cursor != nil && result.count < 512
            items = result
            error = nil
        } catch { self.error = "暂时无法同步记忆。" }
    }

    private func mutate(_ item: MemoryItem, content: String?) async {
        do {
            let key = UUID()
            var body: [String: Any] = ["expected_version": item.version, "idempotency_key": key.uuidString.lowercased()]
            if let content { body["content"] = content }
            _ = try await identity.productRequest(content == nil ? "DELETE" : "PATCH", "v1/memories/" + item.id.uuidString.lowercased(),
                                                  payload: productBody(body), requestID: key)
            await load()
        } catch { self.error = "记忆已变化或连接中断，请刷新后重试。" }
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
    @State private var name = ""
    @State private var useSteps = true
    @State private var useHome = false
    @State private var steps = 5000
    @State private var days = 7
    @State private var key = UUID()
    @State private var expiry: Int64?
    @State private var error: String?
    @State private var saving = false
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            Form {
                TextField("提醒内容", text: $name)
                Section("同时满足所选条件") {
                    Toggle("当天步数", isOn: $useSteps)
                    if useSteps { Stepper("\(steps) 步", value: $steps, in: 500...100000, step: 500) }
                    Toggle("进入家附近", isOn: $useHome)
                    if useHome { Text("请先在「设备监听」登记家附近的位置。").foregroundStyle(.secondary) }
                }
                Stepper("有效期 \(days) 天", value: $days, in: 1...30)
                Button("确认创建提醒") { Task { await save() } }
                    .disabled(saving || name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || (!useHome && !useSteps))
                if let error { Text(error).foregroundStyle(.secondary) }
            }
            .disabled(saving)
            .navigationTitle("条件提醒")
            .toolbar { Button("关闭") { dismiss() }.disabled(saving) }
            .onChange(of: name) { reset() }
            .onChange(of: useSteps) { reset() }
            .onChange(of: steps) { reset() }
            .onChange(of: useHome) { reset() }
            .onChange(of: days) { reset() }
        }
    }

    private func reset() { key = UUID(); expiry = nil }

    private func save() async {
        guard let device = identity.snapshot?.deviceID, !saving else { return }
        saving = true
        defer { saving = false }
        let deadline = expiry ?? Int64(Date().addingTimeInterval(Double(days) * 86400).timeIntervalSince1970 * 1000)
        expiry = deadline
        var conditions: [[String: Any]] = []
        if useSteps { conditions.append(["id":"steps","kind":"health.daily_steps","operator":"gte","value":steps]) }
        if useHome { conditions.append(["id":"home","kind":"location.entered","place_ref":"home"]) }
        do {
            _ = try await identity.productRequest("POST", "v1/tasks", payload: productBody([
                "kind":"event","goal_kind":"notify","instruction":name,"conversation_id":conversation.uuidString.lowercased(),
                "origin_device_id":device.uuidString.lowercased(),"expires_at_ms":deadline,"idempotency_key":key.uuidString.lowercased(),
                "rule":["op":"all","window":["kind":"local_day","time_zone":TimeZone.current.identifier],
                        "conditions":conditions,"emit":["kind":"once_per_window","on_new_subscription":"recheck"]]
            ]), requestID: key)
            didSave()
            dismiss()
        } catch { self.error = "暂时无法创建提醒。可以用相同设置重试。" }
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
