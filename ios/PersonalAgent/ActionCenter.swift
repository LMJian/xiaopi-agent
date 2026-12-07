import EventKit
import Foundation
import Identity
import SwiftUI
import UIKit

private struct CalendarPayload: Codable {
    let title: String
    let startAtMs: Int64
    let endAtMs: Int64
    var start: Date { Date(timeIntervalSince1970: Double(startAtMs) / 1000) }
    var end: Date { Date(timeIntervalSince1970: Double(endAtMs) / 1000) }
}

private struct ProposedReminder: Decodable {
    let instruction: String
    let expiresAtMs: Int64
    let rule: WatchRule
    var expires: Date { Date(timeIntervalSince1970: Double(expiresAtMs) / 1000) }
    var conditions: String {
        rule.conditions.map { leaf in
            if leaf.kind == "health.daily_steps", let count = leaf.value { return "当天达到 \(count) 步" }
            if leaf.kind == "location.entered", leaf.placeRef == "home" { return "进入家附近" }
            return "未知条件"
        }.joined(separator: "，且")
    }
}

private struct PendingApproval: Decodable, Identifiable {
    let approvalId: UUID
    let operationId: UUID
    let version: Int64
    let state: String
    let expiresAtMs: Int64
    let originDeviceId: UUID?
    let arguments: CalendarPayload?
    let reminder: ProposedReminder?
    let action: String?
    var id: UUID { approvalId }
    var supported: Bool { arguments != nil || reminder != nil }
    var title: String { arguments?.title ?? reminder?.instruction ?? "工具操作" }

    private enum CodingKeys: String, CodingKey {
        case approvalId, operationId, version, state, expiresAtMs, originDeviceId, action, arguments
    }

    init(from decoder: Decoder) throws {
        let values = try decoder.container(keyedBy: CodingKeys.self)
        approvalId = try values.decode(UUID.self, forKey: .approvalId)
        operationId = try values.decode(UUID.self, forKey: .operationId)
        version = try values.decode(Int64.self, forKey: .version)
        state = try values.decode(String.self, forKey: .state)
        expiresAtMs = try values.decode(Int64.self, forKey: .expiresAtMs)
        originDeviceId = try values.decodeIfPresent(UUID.self, forKey: .originDeviceId)
        action = try values.decodeIfPresent(String.self, forKey: .action)
        arguments = action == "calendar.create" ? try values.decodeIfPresent(CalendarPayload.self, forKey: .arguments) : nil
        reminder = action == "task.create" ? try values.decodeIfPresent(ProposedReminder.self, forKey: .arguments) : nil
    }
}

private struct CalendarCommand: Codable, Identifiable {
    let commandId: UUID
    let operationId: UUID
    let argumentsDigest: String
    let originDeviceId: UUID
    let action: String
    let expiresAtMs: Int64
    let arguments: CalendarPayload
    var id: UUID { commandId }
}

private struct PermissionPage: Decodable { let items: [PendingApproval]; let nextCursor: String? }

private struct OperationFact: Decodable, Identifiable {
    let operationId: UUID
    let version: Int64
    let state: String
    let disputed: Bool
    let resultProvenance: String
    var id: UUID { operationId }
}

private struct CalendarReconciliation: Identifiable {
    let fact: OperationFact
    let event: CalendarPayload?
    var id: UUID { fact.operationId }
    var canResolve: Bool { fact.state == "unknown" && !fact.disputed }
}

private struct CalendarReconciliationTitle: View {
    let item: CalendarReconciliation

    var body: some View {
        if let event = item.event {
            Text(event.title).font(.headline)
            Text("\(event.start.formatted()) – \(event.end.formatted())")
                .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
        } else {
            Text("日历操作 \(item.id.uuidString.prefix(8))").font(.headline)
            Text("原日程信息不可用").font(.subheadline).foregroundStyle(AppStyle.secondaryText)
        }
    }
}
private struct CommandPage: Decodable { let items: [CalendarCommand] }
private struct StartResponse: Decodable { let operationId: UUID; let granted: Bool }

private struct CalendarRecord: Codable, Identifiable {
    let command: CalendarCommand
    let request: UUID
    var state: String  // claiming/started are uncertain after process loss
    var uploaded: Bool
    var id: UUID { command.id }
}

@MainActor
private final class CalendarInbox: ObservableObject {
    @Published private(set) var approvals: [PendingApproval] = []
    @Published private(set) var commands: [CalendarCommand] = []
    @Published private(set) var unresolved: [CalendarReconciliation] = []
    @Published private(set) var records: [CalendarRecord] = []
    @Published private(set) var error: String?
    @Published private(set) var busy = false
    @Published private(set) var approvalsCursor: String?
    @Published private(set) var loadingApprovals = false
    private var refreshRevision = 0
    private let identity: IdentityStore
    private let operationFilter: UUID?
    private let calendar = EKEventStore()
    private let path: URL

    init(identity: IdentityStore, account: UUID, operationFilter: UUID?) {
        self.identity = identity
        self.operationFilter = operationFilter
        path = identity.localProductDirectory(account).appendingPathComponent("calendar.json")
        if let data = try? Data(contentsOf: path),
           let saved = try? JSONDecoder().decode([CalendarRecord].self, from: data) {
            records = saved
        }
    }

    private func save(_ next: [CalendarRecord]) throws {
        try FileManager.default.createDirectory(at: path.deletingLastPathComponent(), withIntermediateDirectories: true)
        try JSONEncoder().encode(next).write(to: path, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        records = next
    }

    private func replace(_ record: CalendarRecord) throws {
        var next = records.filter { $0.id != record.id }
        next.insert(record, at: 0)
        try save(next)
    }

    private func decode<T: Decodable>(_ type: T.Type, _ data: Data) throws -> T {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(type, from: data)
    }

    private func payload(_ body: [String: Any]) throws -> Data {
        try JSONSerialization.data(withJSONObject: body)
    }

    private func deviceBase() throws -> String {
        guard let device = identity.snapshot?.deviceID else { throw IdentityError.server(status: 401, requestID: nil) }
        return "v1/devices/" + device.uuidString.lowercased() + "/commands"
    }

    func refresh() async {
        refreshRevision += 1
        let revision = refreshRevision
        loadingApprovals = false
        do {
            let data = try await identity.productRequest("GET", "v1/approvals?state=pending")
            guard revision == refreshRevision, !Task.isCancelled else { return }
            let page = try decode(PermissionPage.self, data)
            approvals = page.items
            approvalsCursor = page.nextCursor
            let device = try deviceBase()
            let commandData = try await identity.productRequest("GET", device, device: true)
            guard revision == refreshRevision, !Task.isCancelled else { return }
            commands = try decode(CommandPage.self, commandData).items.filter { pending in
                !records.contains { $0.id == pending.id }
            }
            let history = try decode(PermissionPage.self, await identity.productRequest("GET", "v1/approvals"))
            var pending: [CalendarReconciliation] = []
            let ids = Set(history.items.filter { $0.state == "allowed" }.map { $0.operationId }
                          + records.map { $0.command.operationId })
            let selected = operationFilter.map { [$0] } ?? Array(ids.sorted { $0.uuidString < $1.uuidString }.prefix(32))
            for id in selected {
                guard revision == refreshRevision, !Task.isCancelled else { return }
                let fact = try decode(OperationFact.self, await identity.productRequest("GET", "v1/operations/" + id.uuidString.lowercased()))
                if fact.state == "unknown" || fact.disputed {
                    let event = history.items.first { $0.operationId == id }?.arguments
                        ?? records.first { $0.command.operationId == id }?.command.arguments
                    pending.append(CalendarReconciliation(fact: fact, event: event))
                }
            }
            guard revision == refreshRevision, !Task.isCancelled else { return }
            unresolved = pending.sorted { $0.id.uuidString < $1.id.uuidString }
            error = nil
        } catch {
            guard revision == refreshRevision, !Task.isCancelled else { return }
            self.error = "暂时无法读取审批或设备命令。"
        }
    }

    func loadMoreApprovals() async {
        guard !loadingApprovals, let cursor = approvalsCursor else { return }
        let revision = refreshRevision
        loadingApprovals = true
        defer { if revision == refreshRevision { loadingApprovals = false } }
        do {
            let data = try await identity.productRequest("GET", "v1/approvals?state=pending&cursor=" + cursor)
            guard revision == refreshRevision, approvalsCursor == cursor, !Task.isCancelled else { return }
            let page = try decode(PermissionPage.self, data)
            let existing = Set(approvals.map(\.id))
            approvals.append(contentsOf: page.items.filter { !existing.contains($0.id) })
            approvalsCursor = page.nextCursor
            error = nil
        } catch {
            guard revision == refreshRevision, !Task.isCancelled else { return }
            self.error = "暂时无法读取更多审批，请重试。"
        }
    }

    func decide(_ approval: PendingApproval, allow: Bool) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            let id = UUID()
            let data = try payload(["expected_version": approval.version, "decision": allow ? "allow" : "deny",
                                    "idempotency_key": id.uuidString.lowercased()])
            _ = try await identity.productRequest("POST", "v1/approvals/" + approval.id.uuidString.lowercased() + "/decision",
                                                  payload: data, requestID: id)
            await refresh()
        } catch { self.error = "审批已变化或连接暂不可用，请刷新。" }
    }

    func resolve(_ item: CalendarReconciliation, decision: String, note: String, key: UUID) async throws {
        let data = try await identity.productRequest("POST", "v1/operations/" + item.id.uuidString.lowercased() + "/resolution",
            payload: payload(["expected_version":item.fact.version, "decision":decision, "note":note,
                              "idempotency_key":key.uuidString.lowercased()]), requestID: key)
        updateUnresolved(try decode(OperationFact.self, data), for: item)
    }

    func refreshResolution(_ item: CalendarReconciliation) async throws -> OperationFact {
        let data = try await identity.productRequest("GET", "v1/operations/" + item.id.uuidString.lowercased())
        let updated = try decode(OperationFact.self, data)
        updateUnresolved(updated, for: item)
        return updated
    }

    private func updateUnresolved(_ updated: OperationFact, for item: CalendarReconciliation) {
        if let index = unresolved.firstIndex(where: { $0.id == item.id }) {
            if updated.state == "unknown" || updated.disputed {
                unresolved[index] = CalendarReconciliation(fact: updated, event: item.event)
            } else {
                unresolved.remove(at: index)
            }
        }
    }

    func perform(_ command: CalendarCommand) async {
        guard !busy, !records.contains(where: { $0.id == command.id }), command.action == "calendar.create",
              identity.snapshot?.deviceID == command.originDeviceId, UIApplication.shared.applicationState == .active else { return }
        busy = true
        defer { busy = false }
        do {
            guard try await calendar.requestWriteOnlyAccessToEvents(),
                  UIApplication.shared.applicationState == .active,
                  let target = calendar.defaultCalendarForNewEvents else {
                error = "请在前台允许日历写入后重试。"
                return
            }
            guard command.expiresAtMs > Date().timeIntervalSince1970.milliseconds,
                  command.arguments.end > command.arguments.start else {
                error = "设备命令已过期或时间无效。"
                return
            }
            let path = try deviceBase() + "/" + command.id.uuidString.lowercased() + "/start"
            var record = CalendarRecord(command: command, request: UUID(), state: "claiming", uploaded: false)
            // Persist before asking for permission to start. A lost response must not be replayed as a write.
            try replace(record)
            let data = try await identity.productRequest("POST", path, payload: payload([
                "operation_id": command.operationId.uuidString.lowercased(), "arguments_digest": command.argumentsDigest
            ]), device: true, requestID: record.request)
            let permit = try decode(StartResponse.self, data)
            guard permit.granted, permit.operationId == command.operationId else {
                record.state = "unconfirmed"
                try replace(record)
                error = "没有取得写入许可，请在日历中核对。"
                await refresh()
                return
            }
            record.state = "started"
            try replace(record)
            if UIApplication.shared.applicationState != .active ||
                command.expiresAtMs <= Date().timeIntervalSince1970.milliseconds {
                record.state = "failed"
            } else {
                let event = EKEvent(eventStore: calendar)
                event.calendar = target
                event.title = command.arguments.title
                event.startDate = command.arguments.start
                event.endDate = command.arguments.end
                do {
                    try calendar.save(event, span: .thisEvent)
                    record.state = "succeeded"
                } catch {
                    record.state = "unknown"
                }
            }
            try replace(record)
            try await upload(record)
            await refresh()
        } catch {
            self.error = "操作结果未完全同步。请先核对日历，再重试回传。"
        }
    }

    private func upload(_ input: CalendarRecord) async throws {
        guard input.state == "failed" || input.state == "succeeded" || input.state == "unknown" else { return }
        var record = input
        let path = try deviceBase() + "/" + record.command.id.uuidString.lowercased() + "/result"
        let data = try payload(["operation_id": record.command.operationId.uuidString.lowercased(),
                                "arguments_digest": record.command.argumentsDigest,
                                "result_state": record.state, "result": ["status": record.state],
                                "idempotency_key": record.request.uuidString.lowercased()])
        _ = try await identity.productRequest("POST", path, payload: data, device: true, requestID: record.request)
        record.uploaded = true
        try replace(record)
    }

    func retryResults() async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            for record in records where !record.uploaded { try await upload(record) }
            error = nil
        } catch { self.error = "当前无法回传，设备记录已保留。" }
    }
}

private extension TimeInterval {
    var milliseconds: Int64 { Int64(self * 1000) }
}

struct ActionCenter: View {
    @StateObject private var inbox: CalendarInbox
    @State private var approval: PendingApproval?
    @State private var command: CalendarCommand?
    @State private var resolution: CalendarReconciliation?
    @State private var resolutionSaved = false
    @Environment(\.dismiss) private var dismiss
    @ObservedObject var chat: ConversationStore
    let didChangeTasks: () -> Void
    let operationFilter: UUID?

    init(identity: IdentityStore, account: UUID, chat: ConversationStore, didChangeTasks: @escaping () -> Void, operationFilter: UUID? = nil) {
        self.chat = chat
        self.didChangeTasks = didChangeTasks
        self.operationFilter = operationFilter
        _inbox = StateObject(wrappedValue: CalendarInbox(identity: identity, account: account, operationFilter: operationFilter))
    }

    private var pendingApprovals: some View {
        Section("等待确认") {
            ForEach(inbox.approvals.filter { operationFilter == nil || $0.operationId == operationFilter }) { item in
                Button { approval = item } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(item.title)
                        if let event = item.arguments { Text(event.start, style: .date).font(.caption) }
                        if let id = item.originDeviceId {
                            Text("设备 " + id.uuidString.prefix(8)).font(.caption)
                        }
                    }
                }
                .accessibilityIdentifier("approval." + item.id.uuidString)
            }
            if inbox.approvalsCursor != nil {
                Button("加载更多审批") { Task { await inbox.loadMoreApprovals() } }
                    .disabled(inbox.loadingApprovals)
                    .accessibilityIdentifier("approval.loadMore")
            }
        }
    }

    private var operationList: some View {
        List {
            pendingApprovals
            Section("待设备执行") {
                ForEach(inbox.commands.filter { operationFilter == nil || $0.operationId == operationFilter }) { item in
                    Button(item.arguments.title) { command = item }
                        .accessibilityIdentifier("calendar.command." + item.id.uuidString)
                }
            }
            Section("此设备的日历操作") {
                ForEach(inbox.records.filter { operationFilter == nil || $0.command.operationId == operationFilter }) { item in
                    VStack(alignment: .leading) {
                        Text(item.command.arguments.title)
                        Text(item.state == "succeeded" ? (item.uploaded ? "已写入并回传" : "已写入，待回传") :
                                (item.state == "failed" ? "未写入" : "结果待核对"))
                            .font(.caption).foregroundStyle(.secondary)
                    }
                }
                Button("重试回传") { Task { await inbox.retryResults() } }
            }
            let unresolved = inbox.unresolved.filter { operationFilter == nil || $0.id == operationFilter }
            if !unresolved.isEmpty {
                Section("结果核对") {
                    ForEach(unresolved) { item in
                        VStack(alignment: .leading, spacing: 6) {
                            CalendarReconciliationTitle(item: item)
                            Text(item.fact.disputed ? "设备结果与已登记结果冲突" : "日历写入结果不明确")
                            if item.fact.resultProvenance == "user_confirmed" { Text("来源为用户核对").font(.caption) }
                            if item.canResolve {
                                Button("已查看系统日历，登记核对结果") {
                                    resolutionSaved = false
                                    resolution = item
                                }
                            }
                        }
                    }
                }
            }
            if resolutionSaved { InlineNotice(text: "已登记核对结果。", symbol: "checkmark.circle") }
            if let error = inbox.error { Text(error).foregroundStyle(.secondary) }
        }
    }

    var body: some View {
        NavigationStack {
            operationList
            .sheet(item: $resolution) { item in
                CalendarResolutionForm(item: item, inbox: inbox) {
                    resolutionSaved = true
                    Task { await inbox.refresh() }
                }
            }
            .navigationTitle("审批与设备")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button { Task { await inbox.refresh() } } label: { Image(systemName: "arrow.clockwise") }
                        .accessibilityLabel("刷新待处理事项").disabled(inbox.busy)
                }
                ToolbarItem(placement: .topBarTrailing) { Button("关闭") { dismiss() } }
            }
            .refreshable { await inbox.refresh() }
            .task(id: chat.approvalListRevision) { await inbox.refresh() }
            .onChange(of: inbox.approvals.map(\.id)) { _, ids in
                if let selected = approval, !ids.contains(selected.id) { approval = nil }
            }
            .disabled(inbox.busy)
            .confirmationDialog("允许这项操作？", isPresented: Binding(
                get: { approval != nil }, set: { if !$0 { approval = nil } }
            ), presenting: approval) { item in
                if item.supported {
                    Button("允许") {
                        Task {
                            await inbox.decide(item, allow: true)
                            if item.reminder != nil { didChangeTasks() }
                        }
                    }
                }
                Button("拒绝", role: .destructive) { Task { await inbox.decide(item, allow: false) } }
                Button("稍后", role: .cancel) {}
            } message: { item in
                if let event = item.arguments {
                    Text("\(event.title) · \(event.start.formatted()) 到 \(event.end.formatted())")
                } else if let rule = item.reminder {
                    Text("\(rule.instruction) · \(rule.conditions) · \(rule.rule.window.timeZone) · 截止 \(rule.expires.formatted())")
                }
            }
            .confirmationDialog("在这台设备写入日历？", isPresented: Binding(
                get: { command != nil }, set: { if !$0 { command = nil } }
            ), presenting: command) { item in
                Button("写入") { Task { await inbox.perform(item) } }
                Button("取消", role: .cancel) {}
            } message: { item in
                Text("\(item.arguments.title) · \(item.arguments.start.formatted()) 到 \(item.arguments.end.formatted())")
            }
        }
    }
}

private struct CalendarResolutionForm: View {
    private enum Work: String {
        case submitting = "正在登记"
        case refreshing = "正在刷新核对状态"
    }

    let item: CalendarReconciliation
    let inbox: CalendarInbox
    let didSave: () -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var note = ""
    @State private var work: Work?
    @State private var refreshedFact: OperationFact?
    @State private var requiresRefresh = false
    @State private var error: String?
    @State private var attempt: (decision: String, note: String, key: UUID)?

    private var cleanNote: String { note.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var noteTooLong: Bool { cleanNote.utf8.count > 8192 }
    private var currentItem: CalendarReconciliation {
        CalendarReconciliation(fact: refreshedFact ?? item.fact, event: item.event)
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("待核对的日程") { CalendarReconciliationTitle(item: item) }
                Section("核对说明（必填）") {
                    TextField("你在系统日历里看到了什么？", text: $note, axis: .vertical)
                        .lineLimit(3...6).disabled(work != nil)
                        .accessibilityIdentifier("calendar.resolution.note")
                    if noteTooLong { InlineNotice(text: "核对说明太长，请缩短后重试。") }
                }
                Section("登记结果") {
                    Button("已写入") { submit("confirmed_done") }
                    Button("未写入") { submit("confirmed_not_done") }
                    Button("无法确认") { submit("uncertain") }
                }.disabled(work != nil || requiresRefresh || !currentItem.canResolve || cleanNote.isEmpty || noteTooLong)
                if let work { ProgressView(work.rawValue) }
                if let error { InlineNotice(text: error, symbol: "exclamationmark.circle") }
                if requiresRefresh { Button("刷新核对状态", action: refresh).disabled(work != nil) }
                if !currentItem.canResolve { InlineNotice(text: "这项操作已更新，当前无法登记。") }
            }
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle("登记日历核对结果").navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(work != nil) }
            }
            .interactiveDismissDisabled(work != nil)
        }
    }

    private func submit(_ decision: String) {
        let text = cleanNote
        guard work == nil, !requiresRefresh, currentItem.canResolve, !text.isEmpty, !noteTooLong else { return }
        let key = attempt.flatMap { $0.decision == decision && $0.note == text ? $0.key : nil } ?? UUID()
        attempt = (decision, text, key)
        work = .submitting
        error = nil
        Task {
            defer { work = nil }
            do {
                try await inbox.resolve(currentItem, decision: decision, note: text, key: key)
                didSave()
                dismiss()
            } catch let failure {
                requiresRefresh = (failure as? IdentityError)?.status == 409
                error = productErrorText(failure)
            }
        }
    }

    private func refresh() {
        guard work == nil else { return }
        work = .refreshing
        error = nil
        Task {
            defer { work = nil }
            do {
                let latest = try await inbox.refreshResolution(currentItem)
                if latest.version != currentItem.fact.version { attempt = nil }
                refreshedFact = latest
                requiresRefresh = false
            } catch let failure {
                error = productErrorText(failure)
            }
        }
    }
}
