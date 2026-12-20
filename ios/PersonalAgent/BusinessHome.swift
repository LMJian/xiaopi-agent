import CryptoKit
import Foundation
import Identity
import SwiftUI

struct ConversationItem: Decodable, Identifiable {
    let conversationId: UUID
    let lastEventSeq: Int64
    let contextVersion: Int64
    let digestSourceCount: Int?
    let title: String?
    let preview: String?
    let updatedAtMs: Int64?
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
    let messageVersion: Int64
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
    let inputMessageId: UUID?
    let retryOfRunId: UUID?
    let reason: String?
    let recovery: String
    var id: UUID { runId }
}

struct DraftStatus: Codable, Identifiable {
    let runId: UUID
    let runVersion: Int64
    let draftVersion: Int64
    let fragmentSeq: Int64
    let text: String
    var id: UUID { runId }
    var displayID: String { "draft." + runId.uuidString.lowercased() }
}
struct ConversationAction: Decodable {
    let approval: PendingApproval
    let operation: OperationFact
    let taskId: UUID?
}

private struct ConversationRunSnapshot: Decodable {
    let run: RunStatus
    let action: ConversationAction?

    init(from decoder: Decoder) throws {
        run = try RunStatus(from: decoder)
        action = try decoder.container(keyedBy: CodingKeys.self).decodeIfPresent(ConversationAction.self, forKey: .action)
    }

    private enum CodingKeys: String, CodingKey { case action }
}

private struct ConversationPage: Decodable {
    let digestSourceCount: Int?
    let snapshotSeq: Int64
    let contextVersion: Int64
    let messages: [ChatMessage]
    let runs: [ConversationRunSnapshot]
    let draftSnapshots: [DraftStatus]
    let calendarDraft: CalendarInputDraft?
    let nextCursor: String?
}

private struct HistoryClearResult: Decodable {
    let version: Int64
}

struct QueuedMessage: Codable, Identifiable {
    let id: UUID
    let text: String
    let taskContext: TaskChatContext?
    var suggestionMessageId: UUID?
    var conflict: Bool?
}

struct TaskAttemptDetail: Codable {
    let occurrenceId: UUID
    let runId: UUID?
    let operationId: UUID?
    let operationVersion: Int64?
    let approvalId: UUID?
}

struct TaskDetailState: Codable {
    let conversationId: UUID
    let stage: String
    let allowedActions: [String]
    let latestOccurrence: TaskAttemptDetail?
    let resultMessageId: UUID?
    let deviceTrigger: DeviceTriggerStatus?
}

struct DeviceTriggerStatus: Codable, Equatable {
    let eventId: UUID
    let dispatchId: UUID
    let updatedAtMs: Int64
    let state: String
}

struct TaskContinuationPayload: Codable {
    let mode: String
    let expectedTaskVersion: Int64
    let expectedOccurrenceId: UUID?
    let expectedOperationVersion: Int64?

    var request: [String: Any] {
        var value: [String: Any] = ["mode": mode, "expected_task_version": expectedTaskVersion,
                                    "expected_operation_version": expectedOperationVersion as Any? ?? NSNull()]
        if let expectedOccurrenceId { value["expected_occurrence_id"] = expectedOccurrenceId.uuidString.lowercased() }
        return value
    }
}

struct TaskChatContext: Codable {
    let taskId: UUID
    let conversationId: UUID
    let title: String
    let expiresAtMs: Int64
    let continuation: TaskContinuationPayload

    init?(task: ProductTask, mode: String) {
        guard task.detail.allowedActions.contains(mode) else { return nil }
        taskId = task.id
        conversationId = task.detail.conversationId
        title = task.title
        expiresAtMs = task.expiresAtMs
        continuation = TaskContinuationPayload(mode: mode, expectedTaskVersion: task.taskVersion,
                                               expectedOccurrenceId: task.detail.latestOccurrence?.occurrenceId,
                                               expectedOperationVersion: task.detail.latestOccurrence?.operationVersion)
    }
}

struct LocalConversation: Codable {
    var digestSourceCount: Int?
    var messages: [ChatMessage] = []
    var pending: [QueuedMessage] = []
    var runs: [RunStatus] = []
    var drafts: [DraftStatus] = []
    var cursor: Int64 = 0
    var contextVersion: Int64 = 0
}

struct ProductTask: Codable, Identifiable {
    let taskId: UUID
    let detail: TaskDetailState
    let timelineSeq: Int64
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
    let expiresAtMs: Int64
    let maxDelayMs: Int64
    let originDeviceId: UUID?
    let conversationId: UUID
    let createdAtMs: Int64
    let rule: WatchRule?
    let schedule: ReminderSchedule?
    let operationId: UUID?
    let latestRunId: UUID?
    let latestOccurrenceState: String?
    let latestOccurrenceDeadlineMs: Int64?
    var id: UUID { taskId }
}

struct TaskPage: Decodable {
    let items: [ProductTask]
    let nextCursor: String?
}

@MainActor
final class ConversationStore: ObservableObject {
    @Published private(set) var list: [ConversationItem] = []
    @Published var searchTarget: MessageLocator?
    @Published private(set) var selected: UUID?
    @Published private(set) var state = LocalConversation()
    @Published private(set) var actionCards: [UUID: ConversationAction] = [:]
    @Published private(set) var calendarDraft: CalendarInputDraft?
    @Published private(set) var retryingRun: UUID?
    @Published private(set) var error: String?
    @Published private(set) var approvalListRevision = 0
    var hasMoreConversations: Bool { conversationCursor != nil }
    @Published private(set) var conversationListState: ListLoadState = .idle
    private var conversationCursor: String?
    private var conversationListRequest = UUID()
    private var sending = false
    private var clearingHistory = false
    private var digestVisibility = UUID()
    private let identity: IdentityStore
    private let account: UUID
    private let directory: URL
    private let presentations: PresentationOutbox
    let calendarInbox: CalendarInbox

    init(identity: IdentityStore, account: UUID) {
        self.identity = identity
        self.account = account
        directory = identity.localProductDirectory(account)
        presentations = PresentationOutbox(identity: identity, account: account)
        calendarInbox = CalendarInbox(identity: identity, account: account)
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
        // A source can be cleared from a different device. Re-fetch derived content on open.
        let saved = value.digestSourceCount.map { LocalConversation(digestSourceCount: $0, pending: value.pending) } ?? value
        let data = try JSONEncoder().encode(saved)
        try data.write(to: url(uuid), options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    }

    private func query(_ name: String, _ value: String) -> String {
        var components = URLComponents()
        components.queryItems = [URLQueryItem(name: name, value: value)]
        return components.string ?? ""
    }

    func refreshList() async { await loadConversations(more: false) }

    func startDigest(_ request: DigestRequest) async throws {
        struct Accepted: Decodable { let conversationId: UUID; let clientMessageId: UUID }
        guard identity.snapshot?.userID == account else { throw IdentityError.response }
        let data = try await identity.productRequest("POST", "v1/conversation-digests",
            payload: productBody(request.payload), requestID: request.message)
        let result = try productDecode(Accepted.self, from: data)
        guard result.conversationId == request.conversation, result.clientMessageId == request.message,
              identity.snapshot?.userID == account else { throw IdentityError.response }
        select(result.conversationId)
        state.digestSourceCount = request.sources.count
    }

    func validateSearchResult(_ item: ConversationItem) async throws -> Bool {
        let path = "v1/conversations/" + item.id.uuidString.lowercased() + query("after", String(item.lastEventSeq))
        let data = try await identity.productRequest("GET", path)
        let page = try productDecode(ConversationPage.self, from: data)
        return identity.snapshot?.userID == account && page.contextVersion == item.contextVersion
            && page.snapshotSeq == item.lastEventSeq
    }

    func loadMoreConversations() async { await loadConversations(more: true) }

    func loadConversations(more: Bool) async {
        guard !Task.isCancelled, !more || (!conversationListState.isLoading && conversationCursor != nil) else { return }
        let request = UUID()
        conversationListRequest = request
        let previous: ListLoadState = conversationListState.isLoading ? (list.isEmpty ? .idle : .loaded) : conversationListState
        conversationListState = .loading
        do {
            let suffix = more ? conversationCursor.map { query("cursor", $0) } ?? "" : ""
            let data = try await identity.productRequest("GET", "v1/conversations" + suffix)
            let page = try productDecode(ConversationList.self, from: data)
            try Task.checkCancellation()
            guard conversationListRequest == request else { return }
            if more {
                let known = Set(list.map(\.id))
                list.append(contentsOf: page.items.filter { !known.contains($0.id) })
            } else { list = page.items }
            conversationCursor = page.nextCursor
            conversationListState = .loaded
        } catch {
            guard conversationListRequest == request else { return }
            conversationListState = Task.isCancelled ? previous : .failed(productErrorText(error), more: more)
        }
    }

    private func createConversation(_ id: UUID) async throws -> ConversationItem {
        let data = try await identity.productRequest("POST", "v1/conversations",
                                                     payload: productBody(["client_conversation_id": id.uuidString.lowercased()]))
        return try productDecode(ConversationItem.self, from: data)
    }

    func createReminderConversation(_ id: UUID) async throws -> UUID {
        let added = try await createConversation(id)
        if !list.contains(where: { $0.id == added.id }) { list.insert(added, at: 0) }
        return added.id
    }

    @discardableResult
    func create() async -> UUID? {
        do {
            let added = try await createConversation(UUID())
            if !list.contains(where: { $0.id == added.id }) { list.insert(added, at: 0) }
            select(added.id)
            await refresh()
            return added.id
        } catch {
            report(error)
            return nil
        }
    }

    func queueFirstMessage(_ text: String, conversationID: UUID) async -> Bool {
        guard selected == nil, let clean = validatedMessage(text) else { return false }
        do {
            let added = try await createConversation(conversationID)
            guard selected == nil, identity.snapshot?.userID == account else { return false }
            let next = try queuedState(clean, for: added.id, current: cached(added.id))
            if !list.contains(where: { $0.id == added.id }) { list.insert(added, at: 0) }
            state = next
            selected = added.id
            error = nil
            return true
        } catch {
            report(error)
            return false
        }
    }

    func select(_ uuid: UUID) {
        if selected == uuid { return }
        digestVisibility = UUID()
        selected = uuid
        actionCards = [:]
        calendarDraft = nil
        do {
            state = try cached(uuid)
            if let count = list.first(where: { $0.id == uuid })?.digestSourceCount {
                state.digestSourceCount = count
            }
        } catch {
            state = LocalConversation()
            report(error)
        }
    }

    // Never restore a derived reply from memory without rechecking its sources.
    func hideDigest(_ uuid: UUID) {
        guard selected == uuid, let count = state.digestSourceCount else { return }
        digestVisibility = UUID()
        state = LocalConversation(digestSourceCount: count, pending: state.pending)
    }

    func invalidateDigestPreviews() {
        conversationListRequest = UUID()
        list.removeAll { $0.digestSourceCount != nil }
        if conversationListState.isLoading { conversationListState = list.isEmpty ? .idle : .loaded }
    }

    func enqueue(_ text: String, in uuid: UUID, taskContext: TaskChatContext? = nil, quote: UUID? = nil) -> Bool {
        guard selected == uuid, identity.snapshot?.userID == account, taskContext == nil || taskContext?.conversationId == uuid else { return false }
        guard let clean = validatedMessage(text) else { return false }
        guard !clearingHistory, state.digestSourceCount == nil || !state.messages.isEmpty else { return false }
        if state.digestSourceCount != nil && clean.unicodeScalars.count > 500 {
            error = "补充要求最多 500 字。"
            return false
        }
        guard state.pending.count < 32 else {
            error = "待同步队列已满，请先同步再发送。"
            return false
        }
        do {
            state = try queuedState(clean, for: uuid, current: state, taskContext: taskContext, quote: quote)
            error = nil
            return true
        } catch {
            report(error)
            return false
        }
    }

    private func validatedMessage(_ text: String) -> String? {
        let clean = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !clean.isEmpty else { return nil }
        guard clean.unicodeScalars.count <= 8192 else {
            error = "消息最多可包含 8192 个字符。"
            return nil
        }
        return clean
    }

    private func queuedState(_ text: String, for uuid: UUID, current: LocalConversation,
                             taskContext: TaskChatContext? = nil, quote: UUID? = nil) throws -> LocalConversation {
        var next = current
        next.pending.append(QueuedMessage(id: UUID(), text: text, taskContext: taskContext, suggestionMessageId: quote, conflict: nil))
        try persist(next, for: uuid)
        return next
    }

    func flush() async {
        guard !sending, !clearingHistory, let uuid = selected else { return }
        guard !state.pending.isEmpty else { await refresh(); return }
        sending = true
        defer { sending = false }
        if state.digestSourceCount != nil && state.cursor == 0 {
            await refresh()
            guard selected == uuid, !state.messages.isEmpty, !Task.isCancelled, !state.pending.isEmpty else { return }
        }
        let path = "v1/conversations/" + uuid.uuidString.lowercased() + "/messages"
        struct Accepted: Decodable { let clientMessageId: UUID }
        var acknowledged = Set<UUID>()
        do {
            for item in state.pending {
                guard selected == uuid else { return }
                guard item.conflict != true else { continue }
                var payload: [String: Any] = ["client_message_id": item.id.uuidString.lowercased(), "content": item.text]
                if let quote = item.suggestionMessageId {
                    payload["suggestion_message_id"] = quote.uuidString.lowercased()
                }
                if let context = item.taskContext {
                    payload["target_task_id"] = context.taskId.uuidString.lowercased()
                    payload["task_continuation"] = context.continuation.request
                }
                do {
                    let data = try await identity.productRequest("POST", path, payload: productBody(payload), requestID: item.id)
                    let result = try productDecode(Accepted.self, from: data)
                    guard result.clientMessageId == item.id else { throw IdentityError.response }
                    acknowledged.insert(item.id)
                } catch {
                    if selected == uuid, state.digestSourceCount != nil,
                       let status = (error as? IdentityError)?.status, [404, 409, 422].contains(status) {
                        state.pending.removeAll { $0.id == item.id }
                        try persist(state, for: uuid)
                        await refresh()
                        self.error = "整理来源不可用。请从历史会话重新选择。"
                        return
                    }
                    if let code = (error as? IdentityError)?.status,
                       (code == 409 && item.taskContext != nil) || ([404, 409, 422].contains(code) && item.suggestionMessageId != nil),
                       selected == uuid, identity.snapshot?.userID == account,
                       let index = state.pending.firstIndex(where: { $0.id == item.id }) {
                        var next = state
                        next.pending[index].conflict = true
                        try persist(next, for: uuid)
                        state = next
                        if item.suggestionMessageId != nil {
                            self.error = "引用已失效。请检查建议和授权，或移除引用后重新发送。"
                            continue
                        }
                    }
                    throw error
                }
            }
            guard selected == uuid else { return }
            await refresh(acknowledged: acknowledged)
        } catch {
            report(error)
        }
    }

    func retryContinuation(_ item: QueuedMessage, with context: TaskChatContext) async {
        guard !clearingHistory, let uuid = selected, identity.snapshot?.userID == account,
              context.conversationId == uuid, context.taskId == item.taskContext?.taskId,
              let index = state.pending.firstIndex(where: { $0.id == item.id && $0.conflict == true }) else { return }
        do {
            var next = state
            next.pending[index] = QueuedMessage(id: UUID(), text: item.text, taskContext: context, conflict: nil)
            try persist(next, for: uuid)
            state = next
            await flush()
        } catch { report(error) }
    }

    func discardPending(_ item: QueuedMessage) {
        guard let uuid = selected, identity.snapshot?.userID == account, item.conflict == true else { return }
        do {
            var next = state
            next.pending.removeAll { $0.id == item.id }
            try persist(next, for: uuid)
            state = next
        } catch { report(error) }
    }

    private func snapshot(_ uuid: UUID, after: Int64?) async throws -> (ConversationPage, [ChatMessage]) {
        let path = "v1/conversations/" + uuid.uuidString.lowercased()
        var suffix = after.map { query("after", String($0)) } ?? ""
        var boundary: ConversationPage?
        var messages: [ChatMessage] = []
        var lastSequence = after ?? 0
        repeat {
            try Task.checkCancellation()
            let data = try await identity.productRequest("GET", path + suffix)
            let page = try productDecode(ConversationPage.self, from: data)
            guard selected == uuid else { throw CancellationError() }
            if let saved = boundary, page.snapshotSeq != saved.snapshotSeq || page.contextVersion != saved.contextVersion {
                throw IdentityError.response
            }
            boundary = boundary ?? page
            for message in page.messages {
                guard message.seq > lastSequence, message.seq <= page.snapshotSeq else { throw IdentityError.response }
                lastSequence = message.seq
            }
            messages.append(contentsOf: page.messages)
            suffix = page.nextCursor.map { query("cursor", $0) } ?? ""
        } while !suffix.isEmpty
        guard let boundary else { throw IdentityError.response }
        return (boundary, messages)
    }

    func refresh(acknowledged: Set<UUID> = []) async {
        guard let uuid = selected else { return }
        let visibility = digestVisibility
        let currentVersion = state.contextVersion
        var after = state.cursor > 0 ? state.cursor : nil
        do {
            var (saved, messages) = try await snapshot(uuid, after: after)
            if after != nil, saved.contextVersion != currentVersion {
                after = nil
                (saved, messages) = try await snapshot(uuid, after: nil)
            }
            guard selected == uuid, saved.snapshotSeq >= state.cursor,
                  saved.contextVersion >= state.contextVersion else { return }
            if saved.digestSourceCount != nil && visibility != digestVisibility { return }
            if after != nil, saved.contextVersion != state.contextVersion { return }
            let committed = Set(messages.compactMap { $0.clientMessageId })
            let sameContext = state.contextVersion == saved.contextVersion
            let newerSupplements = sameContext ? state.messages.filter { $0.seq > saved.snapshotSeq } : []
            var next = state
            let retained = after.map { offset in state.messages.prefix { $0.seq <= offset } } ?? []
            next.digestSourceCount = saved.digestSourceCount
            next.messages = Array(retained) + messages + newerSupplements
            // A replayed acceptance can refer to a message already cleared on another device.
            next.pending.removeAll { committed.contains($0.id) || acknowledged.contains($0.id) }
            if after == nil, next.digestSourceCount != nil, saved.snapshotSeq > 0, messages.isEmpty {
                // A lost acknowledgement can replay 202 even after the source was erased.
                next.pending.removeAll()
            }
            next.runs = saved.runs.map(\.run).map { newer in
                let older = state.runs.first(where: { $0.id == newer.id })
                return (older?.runVersion ?? 0) > newer.runVersion ? older ?? newer : newer
            }
            let pendingRuns = Set(next.runs.filter { $0.publicationState == "pending" && $0.state != "failed" && $0.state != "canceled" }.map { $0.id })
            next.drafts = saved.draftSnapshots.filter { pendingRuns.contains($0.id) }
            next.cursor = saved.snapshotSeq
            next.contextVersion = saved.contextVersion
            try persist(next, for: uuid)
            actionCards = Dictionary(uniqueKeysWithValues: saved.runs.compactMap { item in
                guard let action = item.action else { return nil }
                if sameContext, let previous = actionCards[item.run.id], previous.operation.id == action.operation.id,
                   previous.operation.version > action.operation.version {
                    return (item.run.id, previous)
                }
                return (item.run.id, action)
            })
            calendarDraft = saved.calendarDraft
            state = next
            presentations.record(messages.filter { $0.role == "assistant" }.map { receipt($0, stage: "stored") })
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
                if state.pending.contains(where: { $0.conflict != true }) { await flush() }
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

    func retryReply(_ run: RunStatus, in conversation: UUID) async {
        guard selected == conversation, retryingRun == nil else { return }
        retryingRun = run.id
        defer { retryingRun = nil }
        do {
            let path = "v1/conversations/\(conversation.uuidString.lowercased())/runs/\(run.id.uuidString.lowercased())/retry"
            _ = try await identity.productRequest("POST", path, payload: Data("{}".utf8))
            await refresh()
        } catch {
            await refresh()
            report(error)
        }
    }

    func taskForRecovery(_ run: RunStatus, in conversation: UUID) async -> ProductTask? {
        var cursor: String?
        for _ in 0..<4 {
            do {
                let path = "v1/tasks" + (cursor.map { "?cursor=" + $0 } ?? "")
                let data = try await identity.productRequest("GET", path)
                let page = try productDecode(TaskPage.self, from: data)
                if let task = page.items.first(where: { $0.conversationId == conversation && $0.latestRunId == run.id }) {
                    return task
                }
                guard let next = page.nextCursor, next != cursor else { return nil }
                cursor = next
            } catch {
                report(error)
                return nil
            }
        }
        return nil
    }

    @discardableResult
    func supplement(_ locator: MessageLocator) async -> Bool {
        guard selected == locator.conversation, identity.snapshot?.userID == account else { return false }
        let contextVersion = state.contextVersion
        do {
            let data = try await identity.productRequest("GET",
                "v1/conversations/" + locator.conversation.uuidString.lowercased() + "/messages/" + locator.message.uuidString.lowercased())
            let fromServer = try productDecode(ChatMessage.self, from: data)
            guard !Task.isCancelled, selected == locator.conversation, state.contextVersion == contextVersion,
                  identity.snapshot?.userID == account, fromServer.id == locator.message else { return false }
            var next = state
            next.messages.removeAll { $0.id == fromServer.id }
            next.messages.append(fromServer)
            next.messages.sort { $0.seq < $1.seq }
            try persist(next, for: locator.conversation)
            state = next
            if fromServer.role == "assistant" { presentations.record([receipt(fromServer, stage: "stored")]) }
            return true
        } catch {
            if (error as? IdentityError)?.status == 404, selected == locator.conversation,
               state.contextVersion == contextVersion {
                do {
                    var next = state
                    next.messages.removeAll { $0.id == locator.message }
                    try persist(next, for: locator.conversation)
                    state = next
                } catch { report(error) }
            }
            report(error)
            return false
        }
    }

    private func receipt(_ message: ChatMessage, stage: String) -> MessageReceiptEntry {
        MessageReceiptEntry(messageId: message.id, messageVersion: message.messageVersion,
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
            _ = try await identity.productRequest("POST", "v1/proactive-topics/task-review/feedback", payload: productBody([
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
            if let id = actionCards[run.id]?.approval.id { ApprovalFollowup.remove(id, identity: identity) }
            approvalListRevision += 1
            await refresh()
        } catch { report(error) }
    }

    func clearHistory(in uuid: UUID) async {
        guard selected == uuid, !clearingHistory else { return }
        guard !sending else {
            error = "正在发送消息，请稍后再清除。"
            return
        }
        clearingHistory = true
        defer { clearingHistory = false }
        let through = state.cursor
        let version = state.contextVersion
        do {
            let key = UUID()
            let data = try await identity.productRequest("DELETE", "v1/conversations/" + uuid.uuidString.lowercased() + "/history",
                payload: productBody(["expected_context_version": version, "up_to_seq": through,
                               "idempotency_key": key.uuidString.lowercased()]), requestID: key)
            let cleared = try productDecode(HistoryClearResult.self, from: data)
            guard cleared.version > version else { throw IdentityError.response }
            let isSelected = selected == uuid
            invalidateDigestPreviews()
            list.removeAll { $0.id == uuid }
            var next = isSelected ? state : try cached(uuid)
            next.pending.removeAll()
            if next.contextVersion < cleared.version {
                next.messages.removeAll { $0.seq <= through }
                next.runs = []
                next.drafts = []
                next.contextVersion = cleared.version
                if isSelected {
                    actionCards = [:]
                    calendarDraft = nil
                }
            }
            if isSelected { state = next }
            try persist(next, for: uuid)
            NotificationCenter.default.post(name: .xiaopiSourcesChanged, object: SourceInvalidation(account: account, memory: nil, conversation: uuid))
            if isSelected { await refresh() }
        } catch {
            report(error)
        }
    }

    func eraseLocal() {
        try? FileManager.default.removeItem(at: directory)
        actionCards = [:]
        calendarDraft = nil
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

struct ChatHome: View {
    @ObservedObject var chat: ConversationStore
    let identity: IdentityStore
    @State private var draft = {
        #if UI_TESTING
        if ProcessInfo.processInfo.arguments.contains("--ui-test-oversized-first-draft") {
            return String(repeating: "a", count: 8193)
        }
        #endif
        return ""
    }()
    @State private var firstConversationID = UUID()
    @State private var creating = false
    @State private var history = false
    @State private var actions = false

    var body: some View {
        Group {
            if let selected = chat.selected {
                ChatDetail(store: chat, identity: identity, conversation: selected)
                    .id(selected)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: 24) {
                        Image(systemName: "sparkles").font(.system(size: 38, weight: .light))
                            .foregroundStyle(.blue).accessibilityHidden(true)
                        PageHeading(title: "今天想做点什么？", subtitle: "小皮用 AI 帮你梳理安排。创建提醒或写入日历前，会先请你确认。")
                        AppCard {
                            Text("从一句话开始").font(.headline)
                            suggestion("帮我安排一个轻松的散步计划")
                            Divider()
                            suggestion("今天到家后，提醒我拉伸一下")
                        }
                        .disabled(creating)
                    }
                    .padding(22).padding(.top, 30)
                }
                .safeAreaInset(edge: .bottom) {
                    VStack(spacing: 0) {
                        if let error = chat.error {
                            InlineNotice(text: error, symbol: "exclamationmark.circle").padding(.horizontal, 16)
                        }
                        MessageComposer(text: $draft, busy: creating) {
                            guard !creating else { return }
                            creating = true
                            let message = draft
                            Task {
                                defer { creating = false }
                                guard await chat.queueFirstMessage(message, conversationID: firstConversationID) else { return }
                                draft = ""
                                firstConversationID = UUID()
                                await chat.flush()
                            }
                        }
                    }
                }
                .navigationTitle("小皮").navigationBarTitleDisplayMode(.inline)
            }
        }
        .background(AppStyle.background)
        .toolbar {
            ToolbarItem(placement: .topBarLeading) {
                Button("历史会话", systemImage: "text.bubble") { history = true }
                    .labelStyle(.iconOnly).disabled(creating)
            }
            if chat.selected == nil {
                ToolbarItem(placement: .topBarLeading) {
                    TodayOverviewButton(identity: identity, draft: $draft).disabled(creating)
                }
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button("待确认事项", systemImage: "checkmark.bubble") { actions = true }.labelStyle(.iconOnly)
            }
        }
        .sheet(isPresented: $history) { NavigationStack { BusinessHome(chat: chat) } }
        .sheet(isPresented: $actions) { ActionCenter(chat: chat) }
    }

    private func suggestion(_ text: String) -> some View {
        Button { draft = text } label: {
            Label(text, systemImage: "arrow.up.left")
                .multilineTextAlignment(.leading)
                .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                .contentShape(Rectangle())
        }
        .accessibilityHint("填入输入框，发送前可以修改")
    }
}

struct BusinessHome: View {
    @ObservedObject var chat: ConversationStore
    @State private var search = ""
    @State private var selection = UUID()
    private var query: String { search.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var matches: [ConversationItem] {
        guard !query.isEmpty else { return chat.list }
        return chat.list.filter { item in
            [item.title, item.preview].compactMap { $0 }.contains { $0.localizedStandardContains(query) }
        }
    }
    private var hits: [ChatMessage] {
        guard !query.isEmpty else { return [] }
        return chat.state.messages.filter { $0.fallbackText.localizedStandardContains(query) }
    }
    @Environment(\.scenePhase) private var scene
    @State private var creating = false
    @State private var creationError: String?
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 14) {
                PageHeading(title: "之前聊过的事", subtitle: "接着聊，或者开始新的安排。")
                Button {
                    creating = true
                    creationError = nil
                    Task {
                        defer { creating = false }
                        if await chat.create() != nil { dismiss() }
                        else { creationError = chat.error }
                    }
                } label: { Label("新建对话", systemImage: "plus").frame(maxWidth: .infinity).padding(.vertical, 7) }
                    .buttonStyle(.borderedProminent).tint(.blue).disabled(creating)
                NavigationLink {
                    ConversationDigest(chat: chat) { dismiss() }
                } label: {
                    Label("整理对话", systemImage: "text.badge.checkmark")
                        .frame(maxWidth: .infinity, minHeight: 44)
                }.buttonStyle(.bordered).disabled(creating).accessibilityIdentifier("digest.open")
                if let creationError { InlineNotice(text: creationError, symbol: "exclamationmark.circle") }
                let matches = self.matches
                if !query.isEmpty {
                    let hits = self.hits
                    Text("搜索已加载的会话标题、预览和当前对话消息").font(.footnote).foregroundStyle(AppStyle.secondaryText)
                    if let selected = chat.selected, !hits.isEmpty {
                        Text("当前对话").font(.headline)
                        ForEach(hits) { hit in
                            Button {
                                let target = MessageLocator(conversation: selected, message: hit.id)
                                let token = UUID()
                                selection = token
                                Task {
                                    let found = await chat.supplement(target)
                                    guard selection == token, chat.selected == selected else { return }
                                    if found {
                                        chat.searchTarget = target
                                        dismiss()
                                    } else { creationError = "无法打开原消息，请刷新后再试。" }
                                }
                            } label: {
                                Label(hit.fallbackText, systemImage: "text.bubble")
                                    .multilineTextAlignment(.leading).lineLimit(3).frame(minHeight: 44)
                            }.accessibilityIdentifier("history.hit")
                        }
                    }
                    if !matches.isEmpty { Text("相关会话").font(.headline) }
                    if hits.isEmpty && matches.isEmpty, case .loaded = chat.conversationListState {
                        Text(chat.hasMoreConversations ? "暂未找到，可以加载更多对话。" : "已加载内容中没有匹配项。")
                    }
                }
                ForEach(matches) { conversation in
                    Button {
                        if query.isEmpty {
                            chat.select(conversation.id)
                            dismiss()
                        } else {
                            let token = UUID()
                            selection = token
                            Task {
                                do {
                                    let valid = try await chat.validateSearchResult(conversation)
                                    guard selection == token else { return }
                                    if valid {
                                        chat.select(conversation.id)
                                        dismiss()
                                    } else {
                                        creationError = "会话已变化，请重新选择。"
                                        await chat.refreshList()
                                    }
                                } catch {
                                    if selection == token { creationError = productErrorText(error) }
                                }
                            }
                        }
                    } label: {
                        AppCard {
                            if let count = conversation.digestSourceCount {
                                Label("整理 · \(count) 个来源", systemImage: "list.bullet.rectangle")
                                    .font(.caption).foregroundStyle(AppStyle.secondaryText)
                            }
                            Text(conversation.title ?? "新对话").font(.headline).foregroundStyle(.primary).lineLimit(2)
                            if let preview = conversation.preview, !preview.isEmpty {
                                Text(preview).font(.subheadline).foregroundStyle(AppStyle.secondaryText).lineLimit(2)
                            }
                            if let time = conversation.updatedAtMs {
                                Text(Date(timeIntervalSince1970: Double(time) / 1000), style: .date)
                                    .font(.caption).foregroundStyle(AppStyle.secondaryText)
                            }
                        }
                    }
                    .buttonStyle(.plain)
                }
                if chat.hasMoreConversations && !chat.conversationListState.hasPageRetry {
                    Button("加载更多对话") { Task { await chat.loadMoreConversations() } }
                        .disabled(chat.conversationListState.isLoading)
                }
                ListLoadFeedback(state: chat.conversationListState, isEmpty: chat.list.isEmpty,
                                 retry: { more in Task { await chat.loadConversations(more: more) } }) {
                    if query.isEmpty {
                        AppEmptyState(title: "还没有对话", explanation: "从一句话开始，小皮会把结果留在这里。", symbol: "bubble.left")
                    }
                }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("历史会话").navigationBarTitleDisplayMode(.inline)
        .searchable(text: $search, placement: .navigationBarDrawer(displayMode: .always), prompt: "查找历史会话和消息")
        .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } } }
        .task(id: scene) {
            if scene == .active { await chat.refreshList() }
            else { chat.invalidateDigestPreviews() }
        }
        .onChange(of: search) { selection = UUID(); creationError = nil }
        .onDisappear { selection = UUID(); chat.invalidateDigestPreviews() }
        .refreshable { await chat.refreshList() }
    }
}

private extension View {
    func onChatVisibilityChange(_ action: @escaping (Bool) -> Void) -> some View {
        onGeometryChange(for: Bool.self) { proxy in
            guard let viewport = proxy.bounds(of: .scrollView) else { return false }
            return viewport.intersects(CGRect(origin: .zero, size: proxy.size))
        } action: { visible in
            action(visible)
        }
    }
}

struct ChatDetail: View {
    @ObservedObject var store: ConversationStore
    let identity: IdentityStore
    @State var conversation: UUID
    var locator: MessageLocator? = nil
    @State var quotedMessage: UUID? = nil
    @State private var jump: UUID?
    @State private var highlighted: UUID?
    var taskContext: TaskChatContext? = nil
    @State private var draft = ""
    @State private var confirmDelete = false
    @State private var newTask = false
    @State private var atBottom = true
    @State private var historyStart: Int?
    @State private var updatedTaskContext: TaskChatContext?
    @State private var contextEnded = false
    @State private var retryItem: QueuedMessage?
    @State private var retryContext: TaskChatContext?
    @State private var taskError: String?
    @State private var taskActions = false
    @State private var recoveryTask: ProductTask?
    @State private var recoveryPreferences = false
    @State private var taskRequest = UUID()
    @State private var editingDraft = false
    @State private var lookingUpCalendar = false
    @Environment(\.scenePhase) private var scene
    @Environment(\.dynamicTypeSize) private var typeSize

    private var currentTaskContext: TaskChatContext? {
        guard !contextEnded, let value = updatedTaskContext ?? taskContext, value.conversationId == conversation else { return nil }
        return value
    }

    // Measure a page exactly. Very tall messages can skew a lazy stack's
    // scroll estimate, and a full page of them can stall keyboard layout.
    private func pageStart(before end: Int) -> Int {
        let messages = store.state.messages
        var start = end
        var remaining = 8192
        for index in messages.prefix(end).suffix(32).indices.reversed() {
            remaining -= messages[index].fallbackText.unicodeScalars.count
            if remaining < 0 && start < end { break }
            start = index
        }
        return start
    }

    var body: some View {
        let messages = store.state.messages
        let start = historyStart ?? pageStart(before: messages.count)
        ScrollViewReader { scroll in
            ScrollView {
                VStack(alignment: .leading, spacing: 20) {
                    if let count = store.state.digestSourceCount {
                        Label("整理自 \(count) 个对话 · 仅使用选取时的内容", systemImage: "text.badge.checkmark")
                            .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                        if store.state.cursor > 0 && messages.isEmpty {
                            Text("整理历史已清除，请从历史会话重新选择来源。").foregroundStyle(AppStyle.secondaryText)
                        }
                    } else if store.state.messages.isEmpty && store.state.pending.isEmpty {
                        AppEmptyState(title: "小皮在这里", explanation: "告诉我你想做的事。", symbol: "sparkles")
                    }
                    if start > 0, let first = messages.dropFirst(start).first {
                        Button("显示更早的消息") {
                            historyStart = pageStart(before: start)
                            scroll.scrollTo(first.id, anchor: .top)
                        }
                        .buttonStyle(.bordered).controlSize(.large)
                    }
                    ForEach(messages.dropFirst(start)) { message in
                        VStack(alignment: .leading, spacing: 20) {
                            MessageRow(message: message, store: store, identity: identity, conversation: conversation)
                                .background(highlighted == message.id ? Color.accentColor.opacity(0.1) : .clear, in: RoundedRectangle(cornerRadius: 12))
                                .onChatVisibilityChange { visible in
                                    if visible && scene == .active { store.displayed(message) }
                                }
                            if let calendar = store.calendarDraft, calendar.sourceMessageId == message.id, !calendar.isExpired {
                                AppCard {
                                    Text(calendar.fields.title ?? "日程草稿").font(.headline)
                                    if let date = calendar.fields.date {
                                        Text([date, calendar.fields.startLocal, calendar.fields.endDate,
                                              calendar.fields.endLocal, calendar.fields.timeZone].compactMap { $0 }.joined(separator: " · "))
                                            .font(.subheadline)
                                    }
                                    Text("需要补充或检查" + calendar.needs).foregroundStyle(AppStyle.secondaryText)
                                    Button("补充日程") { editingDraft = true }.buttonStyle(.bordered)
                                }
                            }
                            if let run = store.state.runs.first(where: { $0.inputMessageId == message.id }) {
                                if let action = store.actionCards[run.id] {
                                    ConversationActionCard(action: action, inbox: store.calendarInbox, identity: identity,
                                                           refresh: { await store.refresh() })
                                        .id(action.operation.id)
                                }
                                if store.actionCards[run.id]?.approval.supported != true || run.recovery == "retry_publication" {
                                    responseStatus(run)
                                }
                            }
                        }
                        .id(message.id)
                    }
                    ForEach(store.state.drafts, id: \.displayID) { item in
                        VStack(alignment: .leading, spacing: 9) {
                            MessageText(text: item.text, sender: "小皮")
                            Label("正在生成", systemImage: "ellipsis").font(.caption).foregroundStyle(AppStyle.secondaryText)
                        }
                    }
                    ForEach(store.state.digestSourceCount != nil && store.state.cursor == 0 ? [] : store.state.pending) { item in
                        VStack(alignment: .trailing, spacing: 5) {
                            Text(item.text).accessibilityValue(Text("你"))
                                .padding(14).background(Color.blue.opacity(0.1), in: RoundedRectangle(cornerRadius: 20))
                            Text(item.conflict == true ? (item.suggestionMessageId == nil ? "任务状态已变化，原请求已保留" : "引用不可用，消息未发送") : "待同步").font(.caption).foregroundStyle(AppStyle.secondaryText)
                            if item.conflict == true {
                                if item.suggestionMessageId != nil {
                                    Button("去掉引用，重新编辑") {
                                        draft = item.text
                                        quotedMessage = nil
                                        store.discardPending(item)
                                    }.disabled(!draft.isEmpty)
                                } else {
                                    Button("刷新任务状态") { Task { await prepareRetry(item) } }
                                }
                                Button("移除待发送消息", role: .destructive) { store.discardPending(item) }
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .trailing)
                    }
                    ForEach(store.state.runs.filter { $0.inputMessageId == nil && !["succeeded", "failed", "canceled"].contains($0.state) }) { run in
                        responseStatus(run)
                    }
                    if let error = store.error { InlineNotice(text: error, symbol: "exclamationmark.circle") }
                    if typeSize.isAccessibilitySize, let context = currentTaskContext {
                        taskControls(context)
                    }
                    Color.clear.frame(height: 1).id("latest")
                        .onChatVisibilityChange { atBottom = $0 }
                }
                .padding(20)
            }
            .defaultScrollAnchor(.bottom)
            .onChange(of: messages.first?.id, initial: true) { _, _ in
                historyStart = messages.isEmpty ? nil : pageStart(before: messages.count)
            }
            .onChange(of: store.searchTarget, initial: true) { _, value in
                guard let value, value.conversation == conversation, store.selected == conversation else { return }
                jump = value.message
                store.searchTarget = nil
            }
            .task(id: jump) {
                guard let target = jump, let index = messages.firstIndex(where: { $0.id == target }) else { return }
                historyStart = min(start, index)
                highlighted = target
                await Task.yield()
                guard !Task.isCancelled else { return }
                scroll.scrollTo(target, anchor: .center)
                jump = nil
            }
            .onChange(of: store.state.pending.count) { previous, current in
                if current > previous {
                    atBottom = true
                    scroll.scrollTo("latest", anchor: .bottom)
                }
            }
            .onChange(of: messages.count) { previous, _ in
                if previous == 0 || atBottom { scroll.scrollTo("latest", anchor: .bottom) }
            }
            .onChange(of: store.state.drafts.last?.text) { _, _ in
                if atBottom { scroll.scrollTo("latest", anchor: .bottom) }
            }
            .overlay(alignment: .bottomTrailing) {
                if !atBottom {
                    Button { atBottom = true; scroll.scrollTo("latest", anchor: .bottom) } label: {
                        Label("回到最新", systemImage: "arrow.down").font(.caption)
                    }
                    .buttonStyle(.borderedProminent).buttonBorderShape(.capsule).controlSize(.large).padding(12)
                }
            }
        }
        .safeAreaInset(edge: .bottom) {
            VStack(alignment: .leading, spacing: 8) {
                if !typeSize.isAccessibilitySize, let context = currentTaskContext {
                    taskControls(context).padding(.horizontal, 16)
                }
                if let taskError { InlineNotice(text: taskError) }
                if let quotedMessage {
                    HStack {
                        Image(systemName: "quote.bubble")
                        Text(messages.first(where: { $0.id == quotedMessage })?.fallbackText ?? "正在核对引用的建议…")
                            .font(.subheadline).lineLimit(2)
                        Spacer()
                        Button { self.quotedMessage = nil } label: {
                            Label("移除引用", systemImage: "xmark.circle.fill")
                                .labelStyle(.iconOnly).frame(minWidth: 44, minHeight: 44)
                                .contentShape(Rectangle())
                        }
                    }
                    .padding(.horizontal, 16).accessibilityIdentifier("suggestion.quote")
                }
                MessageComposer(text: $draft) {
                    guard store.enqueue(draft, in: conversation, taskContext: currentTaskContext, quote: quotedMessage) else { return }
                    quotedMessage = nil
                    draft = ""
                    Task { await store.flush() }
                }
                .disabled(store.state.digestSourceCount != nil && messages.isEmpty)
            }
        }
        .background(AppStyle.background)
        .navigationTitle("小皮").navigationBarTitleDisplayMode(.inline)
        .toolbar {
            if taskContext == nil && store.state.digestSourceCount == nil {
                ToolbarItem(placement: .topBarLeading) {
                    TodayOverviewButton(identity: identity, draft: $draft)
                }
            }
            ToolbarItem(placement: .topBarTrailing) {
                Menu {
                    Button("新建对话", systemImage: "plus") {
                        Task {
                            if let created = await store.create() { quotedMessage = nil; conversation = created }
                        }
                    }
                    if store.state.digestSourceCount == nil {
                        Button("创建提醒", systemImage: "checkmark.square") { newTask = true }
                    }
                    if taskContext == nil && store.state.digestSourceCount == nil {
                        Button("查看明日空档", systemImage: "calendar.badge.clock") { lookingUpCalendar = true }
                    }
                    Button("重新同步", systemImage: "arrow.clockwise") { Task { await store.flush() } }
                    Button("清除对话历史", systemImage: "trash", role: .destructive) { confirmDelete = true }
                } label: { Label("对话选项", systemImage: "ellipsis.circle") }
                .labelStyle(.iconOnly)
            }
        }
        .sheet(isPresented: $taskActions) {
            ActionCenter(chat: store)
        }
        .sheet(item: $recoveryTask) { task in
            if let account = identity.snapshot?.userID {
                NavigationStack {
                    TaskDetail(task: task, identity: identity, chat: store, account: account) { Task { await store.refresh() } }
                }
            }
        }
        .sheet(isPresented: $recoveryPreferences) {
            NavigationStack { MemoryPanel(identity: identity, chat: store) }
        }
        .confirmationDialog("任务状态已刷新，按当前版本重新提交？", isPresented: Binding(get: { retryContext != nil }, set: { if !$0 { retryContext = nil; retryItem = nil } })) {
            if let item = retryItem, let context = retryContext {
                Button("按当前状态重新提交") { retryContext = nil; retryItem = nil; Task { await store.retryContinuation(item, with: context) } }
            }
        } message: {
            if let context = retryContext {
                Text("任务版本 \(context.continuation.expectedTaskVersion)，操作版本 \(context.continuation.expectedOperationVersion.map(String.init) ?? "无")。原截止 \(Date(timeIntervalSince1970: Double(context.expiresAtMs) / 1000).formatted())。发送内容保持原文。")
            }
        }
        .sheet(isPresented: $newTask) { ReminderForm(identity: identity, chat: store, conversation: conversation) }
        .sheet(isPresented: $lookingUpCalendar) {
            CalendarAvailabilitySheet { request in
                if !draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { draft += "\n" }
                draft += request
            }
        }
        .sheet(isPresented: $editingDraft) {
            if let calendar = store.calendarDraft {
                CalendarDraftEditor(draft: calendar) { text in
                    guard !calendar.isExpired,
                          store.calendarDraft?.sourceMessageId == calendar.sourceMessageId,
                          store.calendarDraft?.version == calendar.version,
                          store.enqueue(text, in: conversation, taskContext: nil) else { return false }
                    Task { await store.flush() }
                    return true
                }
            }
        }
        .confirmationDialog("清除对话历史？", isPresented: $confirmDelete) {
            Button("清除历史", role: .destructive) { Task { await store.clearHistory(in: conversation) } }
        } message: { Text("本机待发送消息和引用此对话的整理历史也会清除。相关记忆会失效，已确认的任务会保留。") }
        .task(id: scene == .active ? conversation : nil) {
            guard scene == .active else { store.hideDigest(conversation); return }
            store.select(conversation)
            await store.flush()
            if let locator, locator.conversation == conversation, await store.supplement(locator) {
                jump = locator.message
            }
            await store.follow(conversation)
        }
        .onDisappear { store.hideDigest(conversation) }
    }
    private func taskControls(_ context: TaskChatContext) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(context.continuation.mode == "review" ? "只读回看 · " + context.title : "继续处理 · " + context.title)
                .font(.subheadline.bold())
            if context.continuation.mode == "revise" {
                Text("改时间请在一条消息中写明日期、起止时间和时区。只改标题可写「只改标题为“新标题”」。")
                    .font(.caption).foregroundStyle(AppStyle.secondaryText)
                Text("原截止 " + Date(timeIntervalSince1970: Double(context.expiresAtMs) / 1000).formatted()).font(.caption)
            }
            CardActions {
                Button("刷新任务状态") { Task { await refreshTaskContext(context) } }
                Button("审批与设备") { taskActions = true }
                Button("结束此任务对话") { contextEnded = true }
            }.font(.caption)
        }
    }

    @ViewBuilder
    private func responseStatus(_ run: RunStatus) -> some View {
        if run.state == "failed" || run.publicationState == "failed" || run.state == "canceled" {
            AppCard {
                let explanation = switch run.recovery {
                case "retry_publication": "回复已生成，等待同步"
                case "review_operation": "请核对原设备操作的结果"
                case "review_suggestion": "偏好候选已保留，等待确认"
                default: run.state == "canceled" ? "这次回复已取消。" :
                    (run.reason == "result_unresolved" ? "回复生成中断，原消息已保留。" : "这次回复未完成，原消息已保留。")
                }
                Text(explanation).font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                    .accessibilityIdentifier("chat.run." + run.id.uuidString.lowercased() + "." + run.state)
                switch run.recovery {
                case "retry_reply", "retry_publication":
                    Button(run.recovery == "retry_reply" ? "重试回复" : "重新同步回复") {
                        Task { await store.retryReply(run, in: conversation) }
                    }
                    .disabled(store.retryingRun != nil)
                    .accessibilityIdentifier("chat.recover.\(run.recovery)")
                case "review_operation":
                    Button("核对日历") {
                        Task {
                            if let task = await store.taskForRecovery(run, in: conversation) {
                                recoveryTask = task
                            } else {
                                taskActions = true
                            }
                        }
                    }
                case "review_suggestion":
                    Button("查看待确认偏好") { recoveryPreferences = true }
                case "sync":
                    Button("重新同步") { Task { await store.refresh() } }
                default:
                    EmptyView()
                }
            }
        } else if run.state != "succeeded" || run.publicationState == "pending" {
            AppCard {
                HStack {
                    ProgressView()
                    Text(["waiting_approval": "等你确认", "waiting_device": "等待原 iPhone 执行", "waiting_result": "正在等待设备结果"][run.state] ??
                         (run.state == "succeeded" ? "正在同步回复" : "正在处理"))
                        .font(.subheadline)
                }
                if run.state == "waiting_approval" {
                    Button("查看待确认事项") { taskActions = true }.font(.subheadline)
                }
                if run.state != "succeeded" {
                    Button("取消这次回复") { Task { await store.cancel(run) } }
                        .buttonStyle(.bordered).controlSize(.large)
                        .accessibilityIdentifier("chat.cancel." + run.id.uuidString.lowercased())
                }
            }
        }
    }

    @discardableResult
    private func refreshTaskContext(_ context: TaskChatContext) async -> TaskChatContext? {
        let request = UUID()
        taskRequest = request
        let account = identity.snapshot?.userID
        do {
            let data = try await identity.productRequest("GET", "v1/tasks/" + context.taskId.uuidString.lowercased())
            let task = try productDecode(ProductTask.self, from: data)
            guard taskRequest == request, identity.snapshot?.userID == account,
                  conversation == context.conversationId else { return nil }
            guard let next = TaskChatContext(task: task, mode: context.continuation.mode) else {
                taskError = "当前任务阶段已变化，请返回任务详情选择下一步。"
                return nil
            }
            if let older = updatedTaskContext, older.taskId == next.taskId {
                guard next.continuation.expectedTaskVersion >= older.continuation.expectedTaskVersion else { return nil }
                if next.continuation.expectedTaskVersion == older.continuation.expectedTaskVersion,
                   next.continuation.expectedOccurrenceId == older.continuation.expectedOccurrenceId {
                    guard (next.continuation.expectedOperationVersion ?? 0) >= (older.continuation.expectedOperationVersion ?? 0) else { return nil }
                }
            }
            updatedTaskContext = next
            taskError = nil
            return next
        } catch {
            if taskRequest == request { taskError = productErrorText(error) }
            return nil
        }
    }

    private func prepareRetry(_ item: QueuedMessage) async {
        guard let context = item.taskContext else { return }
        guard let latest = await refreshTaskContext(context) else { return }
        retryItem = item
        retryContext = latest
    }

}

private struct MessageComposer: View {
    @Binding var text: String
    var busy = false
    let send: () -> Void
    @FocusState private var editing: Bool
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        HStack(alignment: .bottom, spacing: 10) {
            TextField("和小皮说说你的安排…", text: $text, axis: .vertical)
                .lineLimit(1...(typeSize.isAccessibilitySize ? 2 : 6)).focused($editing).padding(.vertical, 10).padding(.leading, 8)
                .accessibilityIdentifier("chat.input").disabled(busy)
            Button {
                send()
                if text.isEmpty { editing = false }
            } label: {
                Image(systemName: busy ? "hourglass" : "arrow.up")
                    .font(.headline).foregroundStyle(Color(uiColor: .systemBackground))
                    .padding(8)
                    .frame(minWidth: 44, minHeight: 44)
                    .background(AppStyle.actionFill, in: Circle())
                    .contentShape(Rectangle())
            }
            .disabled(busy || text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            .accessibilityLabel("发送消息").accessibilityIdentifier("chat.send")
        }
        .padding(8)
        .background(AppStyle.surface, in: RoundedRectangle(cornerRadius: 26))
        .overlay(RoundedRectangle(cornerRadius: 26).strokeBorder(Color.primary.opacity(0.08)))
        .padding(.horizontal, 16).padding(.vertical, 8)
        .background(AppStyle.background)
        if editing {
            KeyboardDoneBar { editing = false }
        }
    }
}

private struct MessageRow: View {
    let message: ChatMessage
    @ObservedObject var store: ConversationStore
    let identity: IdentityStore
    let conversation: UUID

    var body: some View {
        VStack(alignment: message.role == "user" ? .trailing : .leading, spacing: 9) {
            if message.role == "user" {
                Text(message.fallbackText).textSelection(.enabled).accessibilityValue(Text("你"))
                    .padding(.horizontal, 16).padding(.vertical, 13)
                    .background(Color.blue.opacity(0.1), in: RoundedRectangle(cornerRadius: 20))
                    .padding(.leading, 35)
            } else {
                MessageText(text: message.fallbackText, sender: "小皮")
                if message.role == "assistant", store.state.digestSourceCount == nil {
                    NavigationLink {
                        MemoryReferencesView(identity: identity, chat: store, conversation: conversation, message: message.id)
                    } label: {
                        Label("本次提供的偏好", systemImage: "person.text.rectangle")
                            .font(.subheadline).frame(minHeight: 44)
                    }.accessibilityIdentifier("message.memoryReferences")
                }
                if message.candidateId != nil {
                    Menu {
                        Button("有用") { Task { await store.feedback(message, kind: "useful") } }
                        Button("无用") { Task { await store.feedback(message, kind: "not_useful") } }
                        Button("太频繁") { Task { await store.feedback(message, kind: "too_frequent") } }
                        Button("关闭任务回顾", role: .destructive) { Task { await store.feedback(message, kind: "stop_topic") } }
                    } label: {
                        Label("任务回顾反馈", systemImage: "hand.thumbsup")
                            .font(.subheadline).frame(minHeight: 44).contentShape(Rectangle())
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: message.role == "user" ? .trailing : .leading)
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
