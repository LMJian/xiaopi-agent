import CryptoKit
import Foundation
import Identity
import SwiftUI

struct ConversationItem: Decodable, Identifiable {
    let conversationId: UUID
    let lastEventSeq: Int64
    var id: UUID { conversationId }
}

private struct ConversationList: Decodable {
    let items: [ConversationItem]
    let nextCursor: String?
}

struct ChatMessage: Codable, Identifiable {
    let messageId: UUID
    let clientMessageId: UUID?
    let role: String
    let messageVersion: Int64?
    let candidateId: UUID?
    let seq: Int64
    let fallbackText: String
    var id: UUID { messageId }
}

struct RunStatus: Codable, Identifiable {
    let runId: UUID
    let runVersion: Int64
    let state: String
    let publicationState: String
    var id: UUID { runId }
}

struct DraftStatus: Codable, Identifiable {
    let runId: UUID
    let runVersion: Int64
    let draftVersion: Int64
    let fragmentSeq: Int64
    let text: String
    var id: UUID { runId }
}
private struct ConversationPage: Decodable {
    let snapshotSeq: Int64
    let contextVersion: Int64
    let messages: [ChatMessage]
    let runs: [RunStatus]
    let draftSnapshots: [DraftStatus]
    let nextCursor: String?
}

private struct HistoryClearResult: Decodable {
    let version: Int64
}

struct QueuedMessage: Codable, Identifiable {
    let id: UUID
    let text: String
}

struct LocalConversation: Codable {
    var messages: [ChatMessage] = []
    var pending: [QueuedMessage] = []
    var runs: [RunStatus] = []
    var drafts: [DraftStatus]?
    var cursor: Int64 = 0
    var contextVersion: Int64 = 0
}

private struct ProductTask: Decodable, Identifiable {
    let taskId: UUID
    let taskVersion: Int64
    let kind: String
    let goalKind: String
    let intentState: String
    let lifecycleState: String
    let latestOccurrenceId: UUID?
    let operationState: String?
    let publicationState: String?
    let disputed: Bool?
    let listenerState: String?
    let instruction: String?
    var id: UUID { taskId }
}

private struct TaskPage: Decodable {
    let items: [ProductTask]
    let nextCursor: String?
}

@MainActor
final class ConversationStore: ObservableObject {
    @Published private(set) var list: [ConversationItem] = []
    @Published private(set) var selected: UUID?
    @Published private(set) var state = LocalConversation()
    @Published private(set) var error: String?
    @Published private(set) var approvalListRevision = 0
    private var sending = false
    private let identity: IdentityStore
    private let directory: URL
    private let presentations: PresentationOutbox

    init(identity: IdentityStore, account: UUID) {
        self.identity = identity
        directory = identity.localProductDirectory(account)
        presentations = PresentationOutbox(identity: identity, account: account)
    }

    private func url(_ uuid: UUID) -> URL {
        directory.appendingPathComponent(uuid.uuidString.lowercased() + ".json")
    }

    private func cached(_ uuid: UUID) throws -> LocalConversation {
        do {
            return try JSONDecoder().decode(LocalConversation.self, from: Data(contentsOf: url(uuid)))
        } catch let failure as CocoaError where failure.code == .fileReadNoSuchFile {
            return LocalConversation()
        }
    }

    private func persist(_ value: LocalConversation, for uuid: UUID) throws {
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let data = try JSONEncoder().encode(value)
        try data.write(to: url(uuid), options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    }

    private func decode<T: Decodable>(_ type: T.Type, _ data: Data) throws -> T {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(type, from: data)
    }

    private func query(_ name: String, _ value: String) -> String {
        var components = URLComponents()
        components.queryItems = [URLQueryItem(name: name, value: value)]
        return components.string ?? ""
    }

    private func body(_ value: [String: Any]) throws -> Data {
        try JSONSerialization.data(withJSONObject: value)
    }

    func refreshList() async {
        do {
            var followed: String?
            var items: [ConversationItem] = []
            repeat {
                let data = try await identity.productRequest("GET", "v1/conversations" + (followed.map { query("cursor", $0) } ?? ""))
                let page = try decode(ConversationList.self, data)
                items.append(contentsOf: page.items)
                followed = page.nextCursor
            } while followed != nil && items.count < 256
            list = items
        } catch {
            report(error)
        }
    }

    func create() async {
        let newID = UUID()
        do {
            let data = try await identity.productRequest("POST", "v1/conversations",
                                                         payload: body(["client_conversation_id": newID.uuidString.lowercased()]))
            let added = try decode(ConversationItem.self, data)
            if !list.contains(where: { $0.id == added.id }) { list.insert(added, at: 0) }
            select(added.id)
            await refresh()
        } catch {
            report(error)
        }
    }

    func select(_ uuid: UUID) {
        if selected == uuid { return }
        selected = uuid
        do {
            state = try cached(uuid)
        } catch {
            state = LocalConversation()
            report(error)
        }
    }

    func enqueue(_ text: String, in uuid: UUID) -> Bool {
        guard selected == uuid else { return false }
        let clean = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !clean.isEmpty else { return false }
        guard clean.unicodeScalars.count <= 8192 else {
            error = "消息最多可包含 8192 个字符。"
            return false
        }
        guard state.pending.count < 32 else {
            error = "待同步队列已满，请先同步再发送。"
            return false
        }
        do {
            var next = state
            next.pending.append(QueuedMessage(id: UUID(), text: clean))
            try persist(next, for: uuid)
            state = next
            error = nil
            return true
        } catch {
            report(error)
            return false
        }
    }

    func flush() async {
        guard !sending, let uuid = selected else { return }
        sending = true
        defer { sending = false }
        let path = "v1/conversations/" + uuid.uuidString.lowercased() + "/messages"
        do {
            for item in state.pending {
                guard selected == uuid else { return }
                _ = try await identity.productRequest("POST", path,
                    payload: body(["client_message_id": item.id.uuidString.lowercased(), "content": item.text]), requestID: item.id)
            }
            await refresh()
        } catch {
            report(error)
        }
    }

    func refresh() async {
        guard let uuid = selected else { return }
        do {
            var cursor: String?
            var boundary: ConversationPage?
            var messages: [ChatMessage] = []
            repeat {
                let path = "v1/conversations/" + uuid.uuidString.lowercased() + (cursor.map { query("cursor", $0) } ?? "")
                let data = try await identity.productRequest("GET", path)
                let page = try decode(ConversationPage.self, data)
                guard selected == uuid else { return }
                if let saved = boundary, page.snapshotSeq != saved.snapshotSeq || page.contextVersion != saved.contextVersion {
                    throw IdentityError.response
                }
                boundary = boundary ?? page
                messages.append(contentsOf: page.messages)
                cursor = page.nextCursor
                guard messages.count <= 4096 else { throw IdentityError.response }
            } while cursor != nil
            guard let saved = boundary, selected == uuid, saved.snapshotSeq >= state.cursor,
                  saved.contextVersion >= state.contextVersion else { return }
            let committed = Set(messages.compactMap { $0.clientMessageId })
            var next = state
            next.messages = messages
            next.pending.removeAll { committed.contains($0.id) }
            next.runs = saved.runs.map { newer in
                let older = state.runs.first(where: { $0.id == newer.id })
                return (older?.runVersion ?? 0) > newer.runVersion ? older ?? newer : newer
            }
            let pendingRuns = Set(next.runs.filter { $0.publicationState == "pending" && $0.state != "failed" && $0.state != "canceled" }.map { $0.id })
            next.drafts = saved.draftSnapshots.filter { pendingRuns.contains($0.id) }
            next.cursor = saved.snapshotSeq
            next.contextVersion = saved.contextVersion
            try persist(next, for: uuid)
            state = next
            presentations.record(next.messages.filter { $0.role == "assistant" }.map { receipt($0, stage: "stored") })
            error = nil
        } catch {
            report(error)
        }
    }

    func follow(_ uuid: UUID) async {
        while !Task.isCancelled {
            guard selected == uuid else { return }
            do {
                let path = "v1/conversations/" + uuid.uuidString.lowercased() + "/events?after=\(state.cursor)"
                let event = try await identity.productRequest("GET", path)
                if String(decoding: event, as: UTF8.self).contains("data: ") || state.runs.contains(where: {
                    !["succeeded", "failed", "canceled"].contains($0.state) || $0.publicationState == "pending"
                }) { await refresh() }
                if !state.pending.isEmpty { await flush() }
                await presentations.flush()
                try await Task.sleep(for: .seconds(2))
            } catch let failure as IdentityError where failure.status == 410 {
                await refresh()
                try? await Task.sleep(for: .seconds(1))
            } catch is CancellationError {
                return
            } catch {
                report(error)
                try? await Task.sleep(for: .seconds(5))
            }
        }
    }

    func supplement(_ locator: MessageLocator) async {
        guard selected == locator.conversation else { return }
        let contextVersion = state.contextVersion
        do {
            let data = try await identity.productRequest("GET",
                "v1/conversations/" + locator.conversation.uuidString.lowercased() + "/messages/" + locator.message.uuidString.lowercased())
            let fromServer = try decode(ChatMessage.self, data)
            guard selected == locator.conversation, state.contextVersion == contextVersion else { return }
            var next = state
            next.messages.removeAll { $0.id == fromServer.id }
            next.messages.append(fromServer)
            next.messages.sort { $0.seq < $1.seq }
            try persist(next, for: locator.conversation)
            state = next
            presentations.record([receipt(fromServer, stage: "stored")])
        } catch { report(error) }
    }

    private func receipt(_ message: ChatMessage, stage: String) -> MessageReceiptEntry {
        MessageReceiptEntry(messageId: message.id, messageVersion: message.messageVersion ?? 1,
                            stage: stage, observedAtMs: Int64(Date().timeIntervalSince1970 * 1000))
    }

    func displayed(_ message: ChatMessage) {
        guard message.role == "assistant" else { return }
        presentations.record([receipt(message, stage: "displayed")])
    }

    func feedback(_ message: ChatMessage, kind: String) async {
        guard let candidate = message.candidateId else { return }
        do {
            let id = UUID()
            _ = try await identity.productRequest("POST", "v1/proactive-topics/task-review/feedback", payload: body([
              "message_id":message.id.uuidString.lowercased(),"candidate_id":candidate.uuidString.lowercased(),
              "feedback":kind,"idempotency_key":id.uuidString.lowercased()
            ]), requestID: id)
            error = nil
        } catch { report(error) }
    }

    func cancel(_ run: RunStatus) async {
        do {
            _ = try await identity.productRequest("POST", "v1/runs/" + run.id.uuidString.lowercased() + "/cancel",
                                                   payload: productBody(["expected_version":run.runVersion]))
            approvalListRevision += 1
            await refresh()
        } catch { report(error) }
    }

    func clearHistory() async {
        guard let uuid = selected else { return }
        let through = state.cursor
        let version = state.contextVersion
        do {
            let key = UUID()
            let data = try await identity.productRequest("DELETE", "v1/conversations/" + uuid.uuidString.lowercased() + "/history",
                payload: body(["expected_context_version": version, "up_to_seq": through,
                               "idempotency_key": key.uuidString.lowercased()]), requestID: key)
            let cleared = try decode(HistoryClearResult.self, data)
            guard cleared.version > version else { throw IdentityError.response }
            let isSelected = selected == uuid
            var next = isSelected ? state : try cached(uuid)
            if next.contextVersion < cleared.version {
                next.messages.removeAll { $0.seq <= through }
                next.runs = []
                next.drafts = nil
                next.contextVersion = cleared.version
                if isSelected { state = next }
                try persist(next, for: uuid)
            }
            if isSelected { await refresh() }
        } catch {
            report(error)
        }
    }

    func eraseLocal() {
        try? FileManager.default.removeItem(at: directory)
        state = LocalConversation()
    }

    private func report(_ failure: Error) {
        if failure is CancellationError { return }
        if let http = failure as? IdentityError, let status = http.status {
            error = status == 409 ? "会话已变化，请刷新后重试。" : "请求失败（\(status)）。可以刷新或重试。"
        } else {
            error = "暂时无法同步，已保存的消息仍可查看。"
        }
    }
}

struct BusinessHome: View {
    @ObservedObject var chat: ConversationStore
    let identity: IdentityStore
    let didChangeTasks: () -> Void
    @State private var showActions = false
    @State private var showTasks = false
    @Environment(\.scenePhase) private var scene

    var body: some View {
        List {
            ForEach(chat.list) { conversation in
                NavigationLink {
                    ChatDetail(store: chat, identity: identity, conversation: conversation.id, didChangeTasks: didChangeTasks)
                } label: {
                    Label("对话 " + conversation.id.uuidString.prefix(8), systemImage: "bubble.left")
                }
            }
            if let error = chat.error { Text(error).foregroundStyle(.secondary) }
        }
        .navigationTitle("对话")
        .toolbar {
            Button("审批") { showActions = true }
            Button("任务") { showTasks = true }
            Button("新对话", systemImage: "plus") { Task { await chat.create() } }
        }
        .sheet(isPresented: $showActions) { if let account = identity.snapshot?.userID { ActionCenter(identity: identity, account: account, chat: chat, didChangeTasks: didChangeTasks) } }
        .sheet(isPresented: $showTasks) { TaskListView(identity: identity, didChangeTasks: didChangeTasks) }
        .task(id: scene) {
            guard scene == .active else { return }
            await chat.refreshList()
        }
        .refreshable { await chat.refreshList() }
    }
}

private struct ChatDetail: View {
    @ObservedObject var store: ConversationStore
    let identity: IdentityStore
    let conversation: UUID
    var locator: MessageLocator? = nil
    var didChangeTasks: () -> Void = {}
    @State private var draft = ""
    @State private var confirmDelete = false
    @State private var newTask = false
    @Environment(\.scenePhase) private var scene

    var body: some View {
        VStack {
            List {
                ForEach(store.state.messages) { message in
                    VStack(alignment: .leading, spacing: 4) {
                        Text(message.role == "user" ? "你" : "小皮").font(.caption)
                            .foregroundStyle(.secondary)
                        Text(message.fallbackText).textSelection(.enabled)
                        if message.candidateId != nil {
                            Menu("反馈") {
                                Button("有用") { Task { await store.feedback(message, kind: "useful") } }
                                Button("无用") { Task { await store.feedback(message, kind: "not_useful") } }
                                Button("太频繁") { Task { await store.feedback(message, kind: "too_frequent") } }
                                Button("关闭任务回顾", role: .destructive) { Task { await store.feedback(message, kind: "stop_topic") } }
                            }
                        }
                    }
                    .onAppear { if scene == .active { store.displayed(message) } }
                }
                ForEach(store.state.drafts ?? []) { item in
                    Text(item.text).foregroundStyle(.secondary)
                }
                ForEach(store.state.pending) { item in
                    VStack(alignment: .leading, spacing: 4) {
                        Text(item.text)
                        Text("待同步").font(.caption).foregroundStyle(.secondary)
                    }
                }
                ForEach(store.state.runs.filter { $0.state == "failed" || $0.state == "canceled" }) { run in
                    Text(run.state == "failed" ? "这次回复未完成" : "这次回复已取消")
                        .font(.caption).foregroundStyle(.secondary)
                }
                ForEach(store.state.runs.filter { !["succeeded","failed","canceled"].contains($0.state) }) { run in
                    HStack {
                        Text(["waiting_approval":"等待审批","waiting_device":"等待设备","waiting_result":"等待操作结果"][run.state] ?? "正在处理")
                            .font(.caption).foregroundStyle(.secondary)
                        Spacer()
                        Button("取消") { Task { await store.cancel(run) } }.font(.caption)
                    }
                }
                if let error = store.error { Text(error).foregroundStyle(.secondary) }
            }
            HStack {
                TextField("输入消息", text: $draft, axis: .vertical).textFieldStyle(.roundedBorder)
                Button("发送", systemImage: "arrow.up.circle.fill") {
                    guard store.enqueue(draft, in: conversation) else { return }
                    draft = ""
                    Task { await store.flush() }
                }
                .disabled(store.selected != conversation || draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
            .padding()
        }
        .navigationTitle("小皮")
        .toolbar {
            Menu {
                Button("创建条件提醒") { newTask = true }
                Button("重新同步") { Task { await store.flush() } }
                Button("清除对话历史", role: .destructive) { confirmDelete = true }
            } label: { Image(systemName: "ellipsis.circle") }
        }
        .sheet(isPresented: $newTask) { EventTaskForm(identity: identity, conversation: conversation, didSave: didChangeTasks) }
        .confirmationDialog("清除对话历史？", isPresented: $confirmDelete) {
            Button("清除历史", role: .destructive) { Task { await store.clearHistory() } }
        } message: { Text("已独立确认的任务会保留。") }
        .task(id: scene) {
            guard scene == .active else { return }
            store.select(conversation)
            if let locator { await store.supplement(locator) }
            await store.flush()
            await store.follow(conversation)
        }
    }
}

private struct TaskListView: View {
    let identity: IdentityStore
    let didChangeTasks: () -> Void
    @State private var items: [ProductTask] = []
    @State private var retryTarget: ProductTask?
    @State private var error = false
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            List {
                ForEach(items) { task in
                    VStack(alignment: .leading, spacing: 4) {
                        Text(task.instruction ?? (task.goalKind == "action" ? "日历操作" : (task.goalKind == "notify" ? "条件提醒" : "任务回顾")))
                        Text(status(task)).font(.caption).foregroundStyle(.secondary)
                        if task.publicationState == "failed", task.latestOccurrenceId != nil,
                           task.operationState == "succeeded", task.disputed != true {
                            Button("重试发布结果") { retryTarget = task }
                        }
                    }
                    .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                        if task.kind != "proactive_topic" && task.intentState != "canceled" && task.lifecycleState == "open" {
                            Button("取消任务", role: .destructive) { Task { await update(task, command: "cancel") } }
                        }
                        if task.kind != "proactive_topic" && task.intentState == "active" && task.lifecycleState == "open" {
                            Button("暂停") { Task { await update(task, command: "pause") } }.tint(.orange)
                        } else if task.kind != "proactive_topic" && task.intentState == "paused" && task.lifecycleState == "open" {
                            Button("恢复") { Task { await update(task, command: "resume") } }.tint(.blue)
                        }
                    }
                }
                if items.isEmpty && !error { Text("暂无任务").foregroundStyle(.secondary) }
                if error { Text("无法同步任务，请下拉刷新。").foregroundStyle(.secondary) }
            }
            .confirmationDialog("重新发布这个结果？", isPresented: Binding(
                get: { retryTarget != nil }, set: { if !$0 { retryTarget = nil } }
            ), presenting: retryTarget) { task in
                Button("发布结果") { Task { await retryPublication(task) } }
            } message: { _ in Text("将使用已确认的日历执行结果。") }
            .navigationTitle("任务")
            .toolbar { Button("关闭") { dismiss() } }
            .task { await load() }
            .refreshable { await load() }
        }
    }

    private func status(_ item: ProductTask) -> String {
        if item.disputed == true { return "执行结果有争议，待核对" }
        if item.operationState == "unknown" { return "执行结果待核对" }
        if item.publicationState == "failed" && item.operationState == "succeeded" { return "已执行，结果发布失败" }
        if item.operationState == "failed" { return "日历操作失败" }
        if item.lifecycleState == "completed" { return "已完成" }
        if item.lifecycleState == "expired" { return "已过期" }
        if item.intentState == "paused" { return "已暂停" }
        if item.intentState == "canceled" { return "已取消" }
        if item.listenerState == "device_inactive" { return "原设备不可用，换设备需重新确认" }
        if item.listenerState == "blocked" { return "端侧权限或监听未就绪" }
        if item.listenerState == "pending_config" { return "等待设备安装规则" }
        return item.kind == "event" ? "等待条件满足" : "等待处理"
    }

    private func retryPublication(_ item: ProductTask) async {
        guard let occurrence = item.latestOccurrenceId else { return }
        let key = UUID()
        do {
            let data = try productBody(["expected_version":item.taskVersion,"mode":"publish","idempotency_key":key.uuidString.lowercased()])
            _ = try await identity.productRequest("POST", "v1/tasks/" + item.id.uuidString.lowercased()
                + "/occurrences/" + occurrence.uuidString.lowercased() + "/retry", payload: data, requestID: key)
            await load()
        } catch { self.error = true }
    }

    private func load() async {
        do {
            let data = try await identity.productRequest("GET", "v1/tasks")
            let decoder = JSONDecoder()
            decoder.keyDecodingStrategy = .convertFromSnakeCase
            items = try decoder.decode(TaskPage.self, from: data).items
            error = false
        } catch { self.error = true }
    }

    private func update(_ task: ProductTask, command: String) async {
        do {
            let key = UUID()
            let data = try JSONSerialization.data(withJSONObject: ["expected_version": task.taskVersion,
                "command": command, "idempotency_key": key.uuidString.lowercased()])
            _ = try await identity.productRequest("PATCH", "v1/tasks/" + task.id.uuidString.lowercased(),
                                                   payload: data, requestID: key)
            didChangeTasks()
            await load()
        } catch { self.error = true }
    }
}


struct NotificationConversation: View {
    @ObservedObject var store: ConversationStore
    let identity: IdentityStore
    let target: MessageLocator

    var body: some View {
        ChatDetail(store: store, identity: identity, conversation: target.conversation, locator: target)
    }
}
