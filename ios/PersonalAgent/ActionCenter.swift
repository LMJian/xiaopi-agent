import EventKit
import Foundation
import Identity
import SwiftUI
import UIKit

struct CalendarPayload: Codable, Equatable {
    let title: String
    let startAtMs: Int64
    let endAtMs: Int64
    let timeZone: String
    var start: Date { Date(timeIntervalSince1970: Double(startAtMs) / 1000) }
    var end: Date { Date(timeIntervalSince1970: Double(endAtMs) / 1000) }
    var zone: TimeZone { Self.resolveZone(timeZone) ?? .gmt }

    static func resolveZone(_ name: String) -> TimeZone? {
        if let named = TimeZone(identifier: name) { return named }
        guard name.count == 9, name.hasPrefix("UTC"), let sign = name.dropFirst(3).first,
              sign == "+" || sign == "-", name.dropFirst(6).first == ":",
              let hours = Int(name.dropFirst(4).prefix(2)), let minutes = Int(name.suffix(2)),
              (0...14).contains(hours), (0...59).contains(minutes), hours < 14 || minutes == 0 else { return nil }
        return TimeZone(secondsFromGMT: (hours * 3600 + minutes * 60) * (sign == "-" ? -1 : 1))
    }
    var summary: String {
        "\(title) · \(dateSummary)"
    }

    var dateSummary: String {
        let formatter = DateFormatter()
        formatter.timeZone = zone
        formatter.dateStyle = .medium
        formatter.timeStyle = .short
        return "\(formatter.string(from: start)) 到 \(formatter.string(from: end)) · \(timeZone)"
    }
}

struct ProposedReminder: Decodable {
    let instruction: String
    let expiresAtMs: Int64
    let rule: WatchRule?
    let schedule: ReminderSchedule?
    var expires: Date { Date(timeIntervalSince1970: Double(expiresAtMs) / 1000) }
    var conditions: String {
        if let schedule { return schedule.firstDescription + " · " + schedule.frequency }
        return rule?.descriptionText ?? "等待确认时间"
    }
    var timeZone: String { schedule?.timeZone ?? rule?.window.timeZone ?? TimeZone.current.identifier }
}

struct PendingApproval: Decodable, Identifiable {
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
    var isCurrent: Bool { state == "pending" && expiresAtMs > Date.now.timeIntervalSince1970.milliseconds }
    var deadlineText: String {
        let expiration = Date(timeIntervalSince1970: Double(expiresAtMs) / 1000)
        return "确认截止 " + expiration.formatted(date: Calendar.current.isDateInToday(expiration) ? .omitted : .abbreviated,
                                                 time: .standard)
    }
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

struct CalendarCommand: Codable, Identifiable {
    let commandId: UUID
    let operationId: UUID
    let argumentsDigest: String
    let originDeviceId: UUID
    let action: String
    let expiresAtMs: Int64
    let arguments: CalendarPayload
    var id: UUID { commandId }
}

struct PermissionPage: Decodable { let items: [PendingApproval]; let nextCursor: String? }

struct OperationFact: Decodable, Identifiable {
    let operationId: UUID
    let version: Int64
    let state: String
    let disputed: Bool
    let resultProvenance: String
    var id: UUID { operationId }
}

struct CalendarReconciliation: Identifiable {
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
            Text(event.dateSummary)
                .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
        } else {
            Text("日历操作 \(item.id.uuidString.prefix(8))").font(.headline)
            Text("原日程信息不可用").font(.subheadline).foregroundStyle(AppStyle.secondaryText)
        }
    }
}
private struct CommandPage: Decodable { let items: [CalendarCommand] }
private struct StartResponse: Decodable { let operationId: UUID; let granted: Bool }

// Only the originating installation can resolve this EventKit identifier.
// Never search by title when a sync has replaced the event or its identifier.
struct CalendarEventLink: Codable, Equatable {
    let identifier: String
    let calendarID: String
    let modified: Date
    let zone: String?
    let payload: CalendarPayload

    init?(_ event: EKEvent, matching payload: CalendarPayload) {
        guard let id = event.eventIdentifier, !id.isEmpty,
              let calendar = event.calendar, calendar.allowsContentModifications,
              let modified = event.lastModifiedDate,
              !event.isAllDay, !event.hasRecurrenceRules, !event.isDetached, !event.hasAttendees,
              event.status != .canceled, event.title == payload.title,
              event.startDate == payload.start, event.endDate == payload.end else { return nil }
        identifier = id
        calendarID = calendar.calendarIdentifier
        self.modified = modified
        zone = event.timeZone?.identifier
        self.payload = payload
    }
}

struct CalendarRecord: Codable, Identifiable {
    enum Change: String, Codable {
        case pending, rescheduled, removed
        var status: String {
            switch self {
            case .pending: "日程变更结果待核对，请查看系统日历"
            case .rescheduled: "已在本机改期"
            case .removed: "已从系统日历撤销"
            }
        }
    }
    let command: CalendarCommand
    let request: UUID
    var state: String  // claiming/started are uncertain after process loss
    var uploaded: Bool
    var link: CalendarEventLink?
    var change: Change?
    var id: UUID { command.id }
    var canRetryUpload: Bool { !uploaded && ["succeeded", "failed", "unknown"].contains(state) }

    var statusText: String {
        if let change { return change.status }
        return switch state {
        case "succeeded": uploaded ? "已写入并回传" : "已写入，待回传"
        case "failed": uploaded ? "未写入" : "未写入，待回传"
        default: canRetryUpload ? "结果待核对，待回传" : "结果待核对"
        }
    }
}

@MainActor
final class CalendarInbox: ObservableObject {
    @Published private(set) var approvals: [PendingApproval] = []
    @Published private(set) var commands: [CalendarCommand] = []
    @Published private(set) var unresolved: [CalendarReconciliation] = []
    @Published private(set) var records: [CalendarRecord] = []
    @Published private(set) var error: String?
    @Published private(set) var busy = false
    @Published private(set) var approvalsCursor: String?
    @Published private(set) var loadingApprovals = false
    @Published private(set) var followupNotice: (id: UUID, text: String)?
    private var refreshRevision = 0
    private let identity: IdentityStore
    private let calendarPermissions = EKEventStore()
    @Published private(set) var calendarAccess = EKEventStore.authorizationStatus(for: .event)
    private let path: URL

    init(identity: IdentityStore, account: UUID) {
        self.identity = identity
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

    private func deviceBase() throws -> String {
        guard let device = identity.snapshot?.deviceID else { throw IdentityError.server(status: 401, requestID: nil) }
        return "v1/devices/" + device.uuidString.lowercased() + "/commands"
    }

    func canFollowUp(_ item: PendingApproval) -> Bool {
        item.isCurrent && item.supported && item.originDeviceId != nil && item.originDeviceId == identity.snapshot?.deviceID
            && item.expiresAtMs > Date.now.addingTimeInterval(60).timeIntervalSince1970.milliseconds
    }

    func followUp(_ item: PendingApproval) async {
        guard !busy else { return }
        guard canFollowUp(item), let reminder = ApprovalFollowup(item, identity: identity) else {
            followupNotice = (item.id, "审批即将到期或设备已变化。请刷新后处理。")
            return
        }
        busy = true
        defer { busy = false }
        followupNotice = nil
        do {
            let message = try await reminder.schedule(identity)
            followupNotice = (item.id, message)
        } catch {
            followupNotice = (item.id, "提醒未设置。请检查网络和通知权限后重试。")
        }
    }

    func refresh(operationFilter: UUID? = nil, findApproval: Bool = false) async {
        refreshRevision += 1
        let revision = refreshRevision
        loadingApprovals = false
        do {
            let data = try await identity.productRequest("GET", "v1/approvals?state=pending")
            guard revision == refreshRevision, !Task.isCancelled else { return }
            var page = try productDecode(PermissionPage.self, from: data)
            if let operationFilter, findApproval {
                while !page.items.contains(where: { $0.operationId == operationFilter }), let next = page.nextCursor {
                    let nextData = try await identity.productRequest("GET", "v1/approvals?state=pending&cursor=" + next)
                    guard revision == refreshRevision, !Task.isCancelled else { return }
                    page = try productDecode(PermissionPage.self, from: nextData)
                    guard page.nextCursor != next else { throw IdentityError.response }
                }
            }
            approvals = page.items
            approvalsCursor = page.nextCursor
            let device = try deviceBase()
            let commandData = try await identity.productRequest("GET", device, device: true)
            guard revision == refreshRevision, !Task.isCancelled else { return }
            commands = try productDecode(CommandPage.self, from: commandData).items
            let history = try productDecode(PermissionPage.self, from: await identity.productRequest("GET", "v1/approvals"))
            var pending: [CalendarReconciliation] = []
            let localUncertain = records.filter { !$0.uploaded || $0.state == "unknown" }
            let candidates = localUncertain.map { $0.command.operationId }
                + history.items.filter { $0.state == "allowed" && $0.action == "calendar.create" }.map { $0.operationId }
                + records.map { $0.command.operationId }
            var seen: Set<UUID> = []
            let selected = operationFilter.map { [$0] } ?? Array(candidates.filter { seen.insert($0).inserted }.prefix(32))
            for id in selected {
                guard revision == refreshRevision, !Task.isCancelled else { return }
                let fact = try productDecode(OperationFact.self, from: await identity.productRequest("GET", "v1/operations/" + id.uuidString.lowercased()))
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
            let page = try productDecode(PermissionPage.self, from: data)
            let existing = Set(approvals.map(\.id))
            approvals.append(contentsOf: page.items.filter { !existing.contains($0.id) })
            approvalsCursor = page.nextCursor
            error = nil
        } catch {
            guard revision == refreshRevision, !Task.isCancelled else { return }
            self.error = "暂时无法读取更多审批，请重试。"
        }
    }

    @discardableResult
    func decide(_ approval: PendingApproval, allow: Bool, edited: CalendarPayload? = nil,
                reminder: [String: Any]? = nil, reloadInbox: Bool = true) async -> Bool {
        guard !busy else { return false }
        guard approval.isCurrent else {
            error = "审批已到期。请返回对话重新发起。"
            ApprovalFollowup.remove(approval.id, identity: identity)
            return false
        }
        busy = true
        defer { busy = false }
        do {
            let id = UUID()
            var request: [String: Any] = ["expected_version": approval.version, "decision": allow ? "allow" : "deny",
                                          "idempotency_key": id.uuidString.lowercased()]
            if let edited {
                request["calendar_arguments"] = ["title": edited.title, "start_at_ms": edited.startAtMs,
                                                 "end_at_ms": edited.endAtMs, "time_zone": edited.timeZone]
            }
            if let reminder { request["reminder_arguments"] = reminder }
            let data = try productBody(request)
            _ = try await identity.productRequest("POST", "v1/approvals/" + approval.id.uuidString.lowercased() + "/decision",
                                                  payload: data, requestID: id)
            ApprovalFollowup.remove(approval.id, identity: identity)
            if followupNotice?.id == approval.id { followupNotice = nil }
            error = nil
            if reloadInbox { await refresh() }
            return true
        } catch {
            self.error = "审批已变化或连接暂不可用，请刷新。"
            return false
        }
    }

    func perform(operation: UUID) async {
        guard !busy else { return }
        error = nil
        do {
            let data = try await identity.productRequest("GET", deviceBase(), device: true)
            guard let command = try productDecode(CommandPage.self, from: data).items.first(where: { $0.operationId == operation }) else {
                error = "这项写入暂不可执行，请刷新日程状态。"
                return
            }
            await perform(command, reloadInbox: false)
        } catch {
            self.error = "暂时无法取得写入请求，请重试。"
        }
    }

    func resolve(_ item: CalendarReconciliation, decision: String, note: String, key: UUID) async throws {
        let data = try await identity.productRequest("POST", "v1/operations/" + item.id.uuidString.lowercased() + "/resolution",
            payload: productBody(["expected_version":item.fact.version, "decision":decision, "note":note,
                              "idempotency_key":key.uuidString.lowercased()]), requestID: key)
        updateUnresolved(try productDecode(OperationFact.self, from: data), for: item)
    }

    func refreshResolution(_ item: CalendarReconciliation) async throws -> OperationFact {
        let data = try await identity.productRequest("GET", "v1/operations/" + item.id.uuidString.lowercased())
        let updated = try productDecode(OperationFact.self, from: data)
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

    private func owns(_ command: CalendarCommand) -> Bool {
        guard let current = identity.snapshot, current.deviceID == command.originDeviceId else { return false }
        return identity.localProductDirectory(current.userID).appendingPathComponent("calendar.json") == path
    }

    func perform(_ command: CalendarCommand, reloadInbox: Bool = true) async {
        guard !busy, !records.contains(where: { $0.id == command.id }), command.action == "calendar.create",
              owns(command), UIApplication.shared.applicationState == .active else { return }
        busy = true
        defer { busy = false }
        error = nil
        do {
            let fullAccess = calendarAccess == .fullAccess || EKEventStore.authorizationStatus(for: .event) == .fullAccess
            let writeAccess = fullAccess ? true : try await calendarPermissions.requestWriteOnlyAccessToEvents()
            guard owns(command) else { return }
            // Use the store that received the user's full-access grant. A
            // separate store can still see the previous write-only calendar.
            let calendar = fullAccess ? calendarPermissions : EKEventStore()
            guard writeAccess,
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
            let data = try await identity.productRequest("POST", path, payload: productBody([
                "operation_id": command.operationId.uuidString.lowercased(), "arguments_digest": command.argumentsDigest
            ]), device: true, requestID: record.request)
            guard owns(command) else { return }
            let permit = try productDecode(StartResponse.self, from: data)
            guard permit.granted, permit.operationId == command.operationId else {
                record.state = "unconfirmed"
                try replace(record)
                error = "没有取得写入许可，请在日历中核对。"
                if reloadInbox { await refresh() }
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
                event.timeZone = command.arguments.zone
                do {
                    try calendar.save(event, span: .thisEvent)
                    record.state = "succeeded"
                    if fullAccess, let id = event.eventIdentifier, let saved = calendar.event(withIdentifier: id) {
                        record.link = CalendarEventLink(saved, matching: command.arguments)
                    }
                } catch {
                    record.state = "unknown"
                }
            }
            try replace(record)
            try await upload(record)
            if reloadInbox { await refresh() }
        } catch {
            self.error = "操作结果未完全同步。请先核对日历，再重试回传。"
        }
    }

    func refreshCalendarAccess() {
        guard !busy else { return }
        calendarAccess = EKEventStore.authorizationStatus(for: .event)
    }

    func requestCalendarManagement() async {
        guard !busy, UIApplication.shared.applicationState == .active else { return }
        busy = true
        defer { busy = false }
        // The system sheet can recreate the requesting card. Publish the
        // grant on the account inbox, even if that card is no longer mounted.
        if (try? await calendarPermissions.requestFullAccessToEvents()) == true {
            calendarAccess = .fullAccess
        } else {
            calendarAccess = EKEventStore.authorizationStatus(for: .event)
        }
    }

    func canManage(_ item: CalendarRecord) -> Bool {
        guard owns(item.command),
              item.command.action == "calendar.create", item.state == "succeeded", item.uploaded,
              !unresolved.contains(where: { $0.id == item.command.operationId }),
              let link = item.link, item.change == nil || item.change == .rescheduled else { return false }
        return records.filter { $0.link?.identifier == link.identifier }.count == 1
    }

    // A local adjustment never replays the original command or changes its creation receipt.
    func changeEvent(_ original: CalendarRecord, reschedule: CalendarPayload?) -> String? {
        guard !busy, UIApplication.shared.applicationState == .active,
              var item = records.first(where: { $0.id == original.id }), canManage(item),
              let link = item.link, original.link == link else {
            return "这条记录已变化或暂时不可用，请重新打开。"
        }
        guard calendarAccess == .fullAccess || EKEventStore.authorizationStatus(for: .event) == .fullAccess else {
            return "请在系统设置中允许完整日历访问，再核对日程。"
        }
        let store = calendarPermissions
        store.reset()
        guard let event = store.event(withIdentifier: link.identifier),
              CalendarEventLink(event, matching: link.payload) == link else {
            return "日程已变更、被移除或不再可写。请到系统日历核对。"
        }
        if let next = reschedule {
            guard next.title == link.payload.title, next.timeZone == link.payload.timeZone, next != link.payload,
                  next.end > next.start, next.end.timeIntervalSince(next.start) <= 86_400 else {
                return "请选择新的时间，日程时长不能超过 24 小时。"
            }
        }
        // Persist the uncertain state before touching EventKit. A crash or ambiguous
        // result must not enable a second attempt against a stale snapshot.
        item.change = .pending
        do { try replace(item) } catch { return "无法保存变更记录，未操作系统日历。" }
        let uncertain = CalendarRecord.Change.pending.status
        do {
            if let next = reschedule {
                event.startDate = next.start
                event.endDate = next.end
                try store.save(event, span: .thisEvent)
                guard let saved = store.event(withIdentifier: link.identifier),
                      let updated = CalendarEventLink(saved, matching: next),
                      updated.calendarID == link.calendarID else { return uncertain }
                item.link = updated
                item.change = .rescheduled
            } else {
                try store.remove(event, span: .thisEvent)
                // A system-wide status lookup may still reflect the previous
                // write-only grant. Verify that the same calendar is readable
                // after the commit before treating a missing event as removed.
                store.reset()
                guard store.calendar(withIdentifier: link.calendarID)?.allowsContentModifications == true,
                      store.event(withIdentifier: link.identifier) == nil else { return uncertain }
                item.link = nil
                item.change = .removed
            }
            try replace(item)
            return nil
        } catch {
            return uncertain
        }
    }

    private func upload(_ input: CalendarRecord) async throws {
        guard input.canRetryUpload else { return }
        guard owns(input.command) else { throw IdentityError.response }
        var record = input
        let path = try deviceBase() + "/" + record.command.id.uuidString.lowercased() + "/result"
        let data = try productBody(["operation_id": record.command.operationId.uuidString.lowercased(),
                                "arguments_digest": record.command.argumentsDigest,
                                "result_state": record.state, "result": ["status": record.state],
                                "idempotency_key": record.request.uuidString.lowercased()])
        _ = try await identity.productRequest("POST", path, payload: data, device: true, requestID: record.request)
        guard owns(input.command) else { throw IdentityError.response }
        record.uploaded = true
        try replace(record)
    }

    func retryResults(operation: UUID? = nil) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        var hasFailedUpload = false
        for record in records where record.canRetryUpload && (operation == nil || record.command.operationId == operation) {
            do {
                try await upload(record)
            } catch {
                hasFailedUpload = true
            }
        }
        error = hasFailedUpload ? "有结果未能回传，设备记录已保留。" : nil
    }
}

extension TimeInterval {
    var milliseconds: Int64 { Int64(self * 1000) }
}

struct ActionCenter: View {
    @ObservedObject private var inbox: CalendarInbox
    @State private var approval: PendingApproval?
    @State private var calendarEdit: PendingApproval?
    @State private var command: CalendarCommand?
    @State private var resolution: CalendarReconciliation?
    @State private var resolutionSaved = false
    @State private var loaded = false
    @Environment(\.dismiss) private var dismiss
    @ObservedObject var chat: ConversationStore
    let operationFilter: UUID?
    let findApproval: Bool

    init(chat: ConversationStore, operationFilter: UUID? = nil,
         findApproval: Bool = false) {
        self.findApproval = findApproval
        self.chat = chat
        self.operationFilter = operationFilter
        self.inbox = chat.calendarInbox
    }

    private func pendingApprovals(_ items: [PendingApproval], hasMore: Bool) -> some View {
        Section("等待确认") {
            ForEach(items) { item in
                Button { approval = item } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(item.title)
                        if let event = item.arguments { Text(event.start, style: .date).font(.caption) }
                        Text(item.deadlineText).font(.caption).foregroundStyle(AppStyle.secondaryText)
                        if let id = item.originDeviceId {
                            Text("设备 " + id.uuidString.prefix(8)).font(.caption)
                        }
                    }
                }
                .accessibilityIdentifier("approval." + item.id.uuidString)
                .disabled(!item.isCurrent)
                if let notice = inbox.followupNotice, notice.id == item.id {
                    Text(notice.text).font(.subheadline)
                }
            }
            if hasMore {
                Button("加载更多审批") { Task { await inbox.loadMoreApprovals() } }
                    .disabled(inbox.loadingApprovals)
                    .accessibilityIdentifier("approval.loadMore")
            }
        }
    }

    private var operationList: some View {
        List {
            let unresolved = inbox.unresolved.filter { operationFilter == nil || $0.id == operationFilter }
            let records = inbox.records.filter { operationFilter == nil || $0.command.operationId == operationFilter }
            let reviewIDs = Set(unresolved.map(\.id))
            // A local claim replaces the execute button immediately, even when the upload fails.
            let started = reviewIDs.union(records.map { $0.command.operationId })
            let approvals = inbox.approvals.filter { operationFilter == nil || $0.operationId == operationFilter }
            let hasMore = inbox.approvalsCursor != nil && !findApproval
            let ready = inbox.commands.filter { (operationFilter == nil || $0.operationId == operationFilter) && !started.contains($0.operationId) }
            let history = records.filter { !reviewIDs.contains($0.command.operationId) }
            if !approvals.isEmpty || hasMore {
                pendingApprovals(approvals, hasMore: hasMore)
            }
            if !ready.isEmpty {
                Section("待设备执行") {
                    CalendarManagementAccess(inbox: inbox)
                    ForEach(ready) { item in
                        Button(item.arguments.title) { command = item }
                            .accessibilityIdentifier("calendar.command." + item.id.uuidString)
                    }
                }
            }
            if !history.isEmpty {
                Section("此设备的日历操作") {
                    ForEach(history) { item in
                        VStack(alignment: .leading) {
                            Text(item.command.arguments.title)
                            Text(item.statusText).font(.caption).foregroundStyle(AppStyle.secondaryText)
                            if let link = item.link, inbox.canManage(item) {
                                Text(link.payload.dateSummary).font(.subheadline)
                                CalendarManageButton(item: item, link: link, inbox: inbox)
                            }
                        }
                    }
                }
            }
            if !unresolved.isEmpty {
                Section("结果核对") {
                    ForEach(unresolved) { item in
                        VStack(alignment: .leading, spacing: 6) {
                            CalendarReconciliationTitle(item: item)
                            if let record = records.first(where: { $0.command.operationId == item.id }) {
                                Text(record.statusText).font(.caption).foregroundStyle(AppStyle.secondaryText)
                            }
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
            if records.contains(where: \.canRetryUpload) {
                Button("重试回传") {
                    Task {
                        await inbox.retryResults(operation: operationFilter)
                        if inbox.error == nil { await inbox.refresh(operationFilter: operationFilter, findApproval: findApproval) }
                    }
                }
            }
            if resolutionSaved { InlineNotice(text: "已登记核对结果。", symbol: "checkmark.circle") }
            if let error = inbox.error { Text(error).foregroundStyle(AppStyle.secondaryText) }
            else if !resolutionSaved && approvals.isEmpty && !hasMore && ready.isEmpty && records.isEmpty && unresolved.isEmpty {
                if loaded { InlineNotice(text: "暂无待处理事项。", symbol: "checkmark.circle") }
                else { ProgressView("正在读取待处理事项") }
            }
        }
    }

    var body: some View {
        NavigationStack {
            operationList
            .sheet(item: $resolution) { item in
                CalendarResolutionForm(item: item, inbox: inbox) {
                    resolutionSaved = true
                    Task { await inbox.refresh(operationFilter: operationFilter, findApproval: findApproval) }
                }
            }
            .sheet(item: $calendarEdit) { item in
                if let event = item.arguments {
                    CalendarApprovalEditor(event: event) { edited in
                        await inbox.decide(item, allow: true, edited: edited)
                    }
                } else if let reminder = item.reminder {
                    ReminderForm(approval: reminder) { edited in
                        await inbox.decide(item, allow: true, reminder: edited)
                    }
                }
            }
            .navigationTitle("审批与设备")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button("刷新待处理事项", systemImage: "arrow.clockwise") { Task { await inbox.refresh(operationFilter: operationFilter, findApproval: findApproval) } }
                        .labelStyle(.iconOnly).disabled(inbox.busy)
                }
                ToolbarItem(placement: .topBarTrailing) { Button("关闭") { dismiss() } }
            }
            .refreshable { await inbox.refresh(operationFilter: operationFilter, findApproval: findApproval) }
            .task(id: chat.approvalListRevision) {
                await inbox.refresh(operationFilter: operationFilter, findApproval: findApproval)
                if !Task.isCancelled { loaded = true }
            }
            .onChange(of: inbox.approvals.map(\.id)) { _, ids in
                if let selected = approval, !ids.contains(selected.id) { approval = nil }
            }
            .disabled(inbox.busy)
            .confirmationDialog("允许这项操作？", isPresented: Binding(
                get: { approval != nil }, set: { if !$0 { approval = nil } }
            ), presenting: approval) { item in
                if item.arguments != nil {
                    Button("编辑日程") { calendarEdit = item }
                }
                if item.reminder != nil {
                    Button("确认或编辑提醒") { calendarEdit = item }
                } else if item.supported {
                    Button("允许") {
                        Task {
                            await inbox.decide(item, allow: true)
                        }
                    }
                }
                Button("拒绝", role: .destructive) { Task { await inbox.decide(item, allow: false) } }
                if inbox.canFollowUp(item) {
                    Button("1 分钟后提醒我") { Task { await inbox.followUp(item) } }
                }
                Button("取消", role: .cancel) {}
            } message: { item in
                if let event = item.arguments {
                    Text(event.summary + "\n" + item.deadlineText)
                } else if let rule = item.reminder {
                    Text("\(rule.instruction) · \(rule.conditions) · \(rule.timeZone) · 提醒有效至 \(rule.expires.formatted())\n\(item.deadlineText)")
                }
            }
            .confirmationDialog("在这台设备写入日历？", isPresented: Binding(
                get: { command != nil }, set: { if !$0 { command = nil } }
            ), presenting: command) { item in
                Button("写入") { Task { await inbox.perform(item) } }
                Button("取消", role: .cancel) {}
            } message: { item in
                Text(item.arguments.summary)
            }
        }
    }
}

private struct CalendarManagementAccess: View {
    @ObservedObject var inbox: CalendarInbox
    @State private var attempted = false

    var body: some View {
        Group {
            if inbox.calendarAccess != .fullAccess { permissionCard }
        }
        // Returning from Settings can change access. Dismissing the system
        // permission sheet only ends inactivity and must not replace its grant
        // with the previous process-wide authorization status.
        .onReceive(NotificationCenter.default.publisher(for: UIApplication.willEnterForegroundNotification)) { _ in
            inbox.refreshCalendarAccess()
        }
    }

    private var permissionCard: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("仅添加日程也能写入。如需之后在小皮改期或撤销，请先允许完整日历访问。")
                .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
            Button("允许后续改期与撤销") {
                Task {
                    await inbox.requestCalendarManagement()
                    attempted = true
                }
            }.buttonStyle(.bordered).disabled(inbox.busy)
            if attempted || inbox.calendarAccess == .denied || inbox.calendarAccess == .restricted {
                Text("无法读取日历，请在系统设置中检查权限。").font(.caption)
            }
        }
    }
}

private struct CalendarManageButton: View {
    let item: CalendarRecord
    let link: CalendarEventLink
    @ObservedObject var inbox: CalendarInbox
    @State private var editing = false

    var body: some View {
        Button("改期或撤销") { editing = true }
            .buttonStyle(.bordered).disabled(inbox.busy)
            .sheet(isPresented: $editing) {
                CalendarChangeSheet(payload: link.payload) { next in
                    inbox.changeEvent(item, reschedule: next)
                }
            }
    }
}

private struct CalendarChangeSheet: View {
    let payload: CalendarPayload
    let apply: (CalendarPayload?) -> String?
    @State private var start: Date
    @State private var end: Date
    @State private var confirming = false
    @State private var removing = false
    @State private var error: String?
    @Environment(\.dismiss) private var dismiss

    init(payload: CalendarPayload, apply: @escaping (CalendarPayload?) -> String?) {
        self.payload = payload
        self.apply = apply
        _start = State(initialValue: payload.start)
        _end = State(initialValue: payload.end)
    }

    var body: some View {
        let next = CalendarPayload(title: payload.title, startAtMs: start.timeIntervalSince1970.milliseconds,
                                   endAtMs: end.timeIntervalSince1970.milliseconds, timeZone: payload.timeZone)
        NavigationStack {
            Form {
                Section("上次写入的日程") {
                    Text(payload.title).font(.headline)
                    Text(payload.dateSummary)
                }
                Section("调整时间") {
                    DatePicker("开始时间", selection: $start)
                    DatePicker("结束时间", selection: $end)
                    Button("顺延 30 分钟") {
                        start.addTimeInterval(1800)
                        end.addTimeInterval(1800)
                    }
                    if end <= start || end.timeIntervalSince(start) > 86_400 {
                        Text("结束时间应晚于开始时间，时长不能超过 24 小时。").foregroundStyle(AppStyle.secondaryText)
                    }
                    Button("预览改期") { removing = false; confirming = true }
                        .disabled(next == payload || end <= start || end.timeIntervalSince(start) > 86_400)
                }
                Section {
                    Button("撤销这条日程", role: .destructive) { removing = true; confirming = true }
                } footer: {
                    Text("只调整这台 iPhone 写入的单次日程。日历账号可能同步变更，原创建记录保留。")
                }
                if let error { InlineNotice(text: error) }
            }
            .environment(\.timeZone, payload.zone)
            .navigationTitle("管理日程").navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } } }
            .alert(removing ? "从系统日历删除这条日程？" : "确认调整日程时间？", isPresented: $confirming) {
                Button(removing ? "确认撤销" : "确认改期", role: removing ? .destructive : nil) {
                    error = apply(removing ? nil : next)
                    if error == nil { dismiss() }
                }
                Button("取消", role: .cancel) {}
            } message: {
                Text(removing ? payload.summary : payload.summary + "\n改为 " + next.dateSummary)
            }
        }
    }
}

struct CalendarApprovalEditor: View {
    let event: CalendarPayload
    let submit: (CalendarPayload) async -> Bool
    @Environment(\.dismiss) private var dismiss
    @State private var title: String
    @State private var start: Date
    @State private var end: Date
    @State private var busy = false
    @State private var failed = false

    init(event: CalendarPayload, submit: @escaping (CalendarPayload) async -> Bool) {
        self.event = event
        self.submit = submit
        _title = State(initialValue: event.title)
        _start = State(initialValue: event.start)
        _end = State(initialValue: event.end)
    }

    var body: some View {
        NavigationStack {
            Form {
                TextField("日程标题", text: $title)
                    .accessibilityIdentifier("calendar.approval.title")
                DatePicker("开始时间", selection: $start)
                DatePicker("结束时间", selection: $end)
                LabeledContent("时区", value: event.timeZone)
                if failed { Text("审批暂未提交，请刷新后再试。").foregroundStyle(AppStyle.secondaryText) }
            }
            .environment(\.timeZone, event.zone)
            .navigationTitle("编辑日程")
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("取消") { dismiss() } }
                ToolbarItem(placement: .confirmationAction) {
                    Button("允许") {
                        Task {
                            busy = true
                            defer { busy = false }
                            let edited = CalendarPayload(title: title.trimmingCharacters(in: .whitespacesAndNewlines),
                                                         startAtMs: start.timeIntervalSince1970.milliseconds,
                                                         endAtMs: end.timeIntervalSince1970.milliseconds,
                                                         timeZone: event.timeZone)
                            if await submit(edited) { dismiss() } else { failed = true }
                        }
                    }
                    .disabled(busy || title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ||
                              title.utf8.count > 240 || end <= start || end.timeIntervalSince(start) > 86_400)
                }
            }
        }
    }
}

struct CalendarResolutionForm: View {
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

struct CalendarInputDraft: Decodable {
    struct Fields: Decodable {
        let title: String?
        let date: String?
        let endDate: String?
        let startLocal: String?
        let endLocal: String?
        let timeZone: String?
    }

    let sourceMessageId: UUID
    let version: Int64
    let expiresAtMs: Int64
    let fields: Fields
    let missingFields: [String]
    let invalidFields: [String]

    var isExpired: Bool { expiresAtMs <= Date.now.timeIntervalSince1970.milliseconds }

    var needs: String {
        let labels = ["title": "标题", "start_local": "开始日期和时间", "end_local": "结束日期和时间", "time_zone": "时区"]
        return (missingFields + invalidFields).compactMap { labels[$0] }.joined(separator: "、")
    }
}

struct CalendarDraftEditor: View {
    let draft: CalendarInputDraft
    let submit: (String) -> Bool
    @Environment(\.dismiss) private var dismiss
    @State private var title: String
    @State private var start: Date
    @State private var end: Date
    @State private var zone: String

    private static func formatter(_ pattern: String) -> DateFormatter {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.calendar = Calendar(identifier: .iso8601)
        // Keep picker values as wall-clock dates. The confirmed time zone is sent separately.
        formatter.timeZone = .gmt
        formatter.dateFormat = pattern
        return formatter
    }

    private static func localDate(_ day: String?, _ clock: String?) -> Date? {
        guard let day, let clock else { return nil }
        let time = clock.split(separator: "T", maxSplits: 1).dropFirst().first.map { String($0.prefix(5)) } ?? clock
        if time == "24:00" {
            return formatter("yyyy-MM-dd HH:mm").date(from: day + " 00:00")?.addingTimeInterval(86_400)
        }
        return formatter("yyyy-MM-dd HH:mm").date(from: day + " " + time)
    }

    init(draft: CalendarInputDraft, submit: @escaping (String) -> Bool) {
        self.draft = draft
        self.submit = submit
        let fields = draft.fields
        let start = Self.localDate(fields.date, fields.startLocal)
            ?? Self.localDate(fields.date, "09:00") ?? .now
        _title = State(initialValue: fields.title ?? "")
        _start = State(initialValue: start)
        _end = State(initialValue: Self.localDate(fields.endDate ?? fields.date, fields.endLocal) ?? start.addingTimeInterval(3600))
        _zone = State(initialValue: fields.timeZone ?? TimeZone.current.identifier)
    }

    var body: some View {
        NavigationStack {
            Form {
                if !draft.needs.isEmpty { Text("请补齐或检查" + draft.needs).foregroundStyle(AppStyle.secondaryText) }
                TextField("日程标题", text: $title)
                DatePicker("开始日期和时间", selection: $start).accessibilityIdentifier("calendar.draft.start")
                DatePicker("结束日期和时间", selection: $end).accessibilityIdentifier("calendar.draft.end")
                TextField("时区", text: $zone).textInputAutocapitalization(.never).autocorrectionDisabled()
                    .accessibilityIdentifier("calendar.draft.zone")
                if end <= start { InlineNotice(text: "结束时间要晚于开始时间。") }
                if draft.isExpired { InlineNotice(text: "这份日程草稿已过期。可以回到对话重新描述。") }
                Button("提交日程信息") {
                    let formatter = Self.formatter("yyyy-MM-dd HH:mm")
                    let message = "补充日程标题「\(title)」，从 \(formatter.string(from: start)) 到 \(formatter.string(from: end))，补充时区 \(zone)。"
                    if submit(message) { dismiss() }
                }
                .disabled(title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                          || title.utf8.count > 240 || end <= start
                          || CalendarPayload.resolveZone(zone) == nil
                          || draft.isExpired)
            }
            .environment(\.timeZone, TimeZone.gmt)
            .navigationTitle("补充日程")
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("取消") { dismiss() } } }
        }
    }
}

struct ConversationActionCard: View {
    let action: ConversationAction
    @ObservedObject var inbox: CalendarInbox
    let identity: IdentityStore
    let refresh: () async -> Void
    @State private var editing = false
    @State private var resolving = false
    @State private var touched = false

    private var approval: PendingApproval { action.approval }
    private var operation: OperationFact { action.operation }
    private var record: CalendarRecord? { inbox.records.first { $0.command.operationId == operation.id } }
    private var isOriginalDevice: Bool { identity.snapshot?.deviceID == approval.originDeviceId }
    private var canConfirm: Bool { approval.isCurrent }
    private var status: String {
        if operation.disputed { return "日历结果存在冲突，请核对" }
        if operation.state == "succeeded" { return record?.change?.status ?? (approval.reminder == nil ? "已写入日历" : "提醒已创建") }
        if record?.state == "succeeded" && operation.state != "failed" { return "已写入日历，待同步" }
        if operation.state == "unknown" || record?.state == "unknown" || record?.state == "unconfirmed" {
            return "日历写入结果待核对"
        }
        if canConfirm { return "等你确认" }
        if approval.state == "pending" || approval.state == "expired" { return "已过期" }
        if approval.state == "denied" { return "已拒绝" }
        switch operation.state {
        case "ready":
            if approval.expiresAtMs <= Date.now.timeIntervalSince1970.milliseconds { return "写入已过期" }
            return isOriginalDevice ? "已确认，等待写入日历" : "等待原 iPhone 写入"
        case "executing": return "等待日历写入结果"
        case "failed": return "未写入日历"
        case "canceled": return "已取消"
        default: return "等待操作状态"
        }
    }

    var body: some View {
        AppCard {
            Text(approval.title).font(.headline)
            if let event = approval.arguments {
                Text(record?.link?.payload.dateSummary ?? event.dateSummary).font(.subheadline)
            } else if let reminder = approval.reminder {
                Text(reminder.conditions).font(.subheadline)
                Text("提醒有效至 " + reminder.expires.formatted()).font(.caption).foregroundStyle(AppStyle.secondaryText)
            }
            Text(status).font(.subheadline).accessibilityIdentifier("chat.action.status")
            if canConfirm && approval.supported {
                Text(approval.deadlineText).font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                if approval.reminder != nil {
                    Button("确认或编辑提醒") { editing = true }.buttonStyle(.borderedProminent)
                } else {
                    Button("确认日程") { Task { _ = await decide(allow: true) } }.buttonStyle(.borderedProminent)
                    Button("编辑日程") { editing = true }
                }
                if inbox.canFollowUp(approval) {
                    Button { Task { await inbox.followUp(approval) } } label: {
                        Text("1 分钟后提醒我").frame(minHeight: 44)
                    }
                        .disabled(inbox.busy)
                }
                if let notice = inbox.followupNotice, notice.id == approval.id {
                    Text(notice.text).font(.subheadline).accessibilityIdentifier("approval.followupStatus")
                }
                Button("拒绝", role: .destructive) { Task { _ = await decide(allow: false) } }
            } else if operation.state == "ready", approval.arguments != nil, isOriginalDevice,
                      record == nil, approval.expiresAtMs > Date.now.timeIntervalSince1970.milliseconds {
                CalendarManagementAccess(inbox: inbox)
                Button("写入日历") {
                    touched = true
                    Task { await inbox.perform(operation: operation.id); await refresh() }
                }.buttonStyle(.borderedProminent)
            } else if operation.state == "succeeded", !operation.disputed, let record,
                      let link = record.link, inbox.canManage(record) {
                CalendarManageButton(item: record, link: link, inbox: inbox)
            } else if operation.state == "unknown", !operation.disputed {
                Button("核对日历") { resolving = true }.buttonStyle(.bordered)
            }
            if let record, record.canRetryUpload {
                Button("同步日历结果") {
                    touched = true
                    Task { await inbox.retryResults(operation: operation.id); await refresh() }
                }
            } else if let record, ["claiming", "started", "unconfirmed"].contains(record.state),
                      operation.state == "ready" || operation.state == "executing" {
                Text("请先检查系统日历，再刷新这项操作。").font(.caption).foregroundStyle(AppStyle.secondaryText)
                Button("刷新日程状态") { Task { await refresh() } }
            }
            if inbox.busy && touched { ProgressView() }
            if touched, let error = inbox.error { InlineNotice(text: error) }
        }
        .disabled(inbox.busy && touched)
        .sheet(isPresented: $editing) {
            if let event = approval.arguments {
                CalendarApprovalEditor(event: event) { await decide(allow: true, edited: $0) }
            } else if let reminder = approval.reminder {
                ReminderForm(approval: reminder) { await decide(allow: true, reminder: $0) }
            }
        }
        .sheet(isPresented: $resolving) {
            CalendarResolutionForm(item: CalendarReconciliation(fact: operation, event: approval.arguments), inbox: inbox) {
                Task { await refresh() }
            }
        }
    }

    private func decide(allow: Bool, edited: CalendarPayload? = nil, reminder: [String: Any]? = nil) async -> Bool {
        touched = true
        let saved = await inbox.decide(approval, allow: allow, edited: edited, reminder: reminder, reloadInbox: false)
        await refresh()
        return saved
    }
}

struct ApprovalFollowupView: View {
    let reminder: ApprovalFollowup
    let identity: IdentityStore
    let inbox: CalendarInbox
    @Environment(\.scenePhase) private var scene
    @State private var action: ConversationAction?
    @State private var unavailable: String?
    @State private var generation = UUID()

    var body: some View {
        ScrollView {
            if let action {
                ConversationActionCard(action: action, inbox: inbox, identity: identity, refresh: reload)
                    .padding(20)
            } else if let unavailable {
                InlineNotice(text: unavailable).padding()
                Button("重新检查") { Task { await reload() } }
            } else {
                ProgressView("正在核对审批状态").padding()
            }
        }
        .navigationTitle("待确认事项")
        .navigationBarTitleDisplayMode(.inline)
        .task(id: scene) {
            guard scene == .active else { return }
            await reload()
        }
        .task(id: reminder.identifier) {
            let seconds = Double(reminder.expiresAtMs) / 1000 - Date.now.timeIntervalSince1970
            if seconds > 0 { try? await Task.sleep(for: .seconds(seconds)) }
            guard !Task.isCancelled else { return }
            action = nil
            unavailable = "审批已到期，请返回对话重新发起。"
        }
    }

    private func reload() async {
        let request = UUID()
        generation = request
        action = nil
        unavailable = nil
        do {
            let current = try await ApprovalFollowup.current([reminder], identity: identity)
            guard generation == request, !Task.isCancelled else { return }
            guard let item = current[reminder.approval] else {
                unavailable = "审批已处理、已过期或不属于当前设备。"
                return
            }
            let data = try await identity.productRequest("GET", "v1/operations/" + item.operationId.uuidString.lowercased())
            let operation = try productDecode(OperationFact.self, from: data)
            guard generation == request, !Task.isCancelled else { return }
            guard item.isCurrent, operation.id == item.operationId, operation.state == "awaiting_approval",
                  ApprovalFollowup(item, identity: identity)?.identifier == reminder.identifier else {
                unavailable = "这项审批已失效。"
                return
            }
            action = ConversationAction(approval: item, operation: operation, taskId: nil)
        } catch {
            guard generation == request, !Task.isCancelled else { return }
            unavailable = "暂时无法核对审批。请检查网络并重试。"
        }
    }
}

struct TodayOverviewButton: View {
    let identity: IdentityStore
    @Binding var draft: String
    @State private var open = false

    var body: some View {
        Button("今日概览", systemImage: "sun.max") { open = true }
            .labelStyle(.iconOnly)
            .sheet(isPresented: $open) {
                CalendarAvailabilitySheet(todayFor: identity) { request in
                    if !draft.isEmpty { draft += "\n" }
                    draft += request
                }
            }
    }
}

private struct TodaySteps: View {
    @EnvironmentObject private var device: DeviceRules
    @Environment(\.scenePhase) private var scene
    @State private var steps: String?

    var body: some View {
        Section("今日步数") {
            if let steps { Text(steps) } else { ProgressView() }
            Button("检查步数权限") {
                Task {
                    await device.authorizeHealth()
                    steps = await device.stepPreview(timeZone: TimeZone.current.identifier)
                }
            }
        }.task(id: scene) {
            steps = nil
            guard scene == .active else { return }
            let value = await device.stepPreview(timeZone: TimeZone.current.identifier)
            if !Task.isCancelled { steps = value }
        }
    }
}

struct CalendarAvailabilitySheet: View {
    private enum Reading {
        case idle, loading, denied, failed, expired, loaded([DateInterval], [String])
    }
    private var calendar: Calendar { .current }
    private var now: Date {
        #if UI_TESTING
        if ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_AVAILABILITY"] == "busy" {
            return calendar.startOfDay(for: .now)
        }
        #endif
        return .now
    }
    var todayFor: IdentityStore? = nil
    let use: (String) -> Void
    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @Environment(\.scenePhase) private var scene
    @State private var reading = Reading.idle
    @State private var displayDay = Date.now
    @State private var selected: DateInterval?
    @State private var title = ""

    var body: some View {
        NavigationStack {
            List {
                Section {
                    Text(todayFor == nil
                         ? "小皮只在本机读取明日的日程时间。选定空档并填写标题后，可把 30 分钟的草稿带入对话。"
                         : "日历和步数仅在本机读取。选定空档并填写标题后，可把 30 分钟的草稿带入对话。")
                        .foregroundStyle(AppStyle.secondaryText)
                }
                if let selected {
                    Section("准备日程") {
                        let end = selected.start.addingTimeInterval(30 * 60)
                        Text(selected.start.formatted(date: .omitted, time: .shortened) + "–" +
                             end.formatted(date: .omitted, time: .shortened))
                        TextField("日程标题", text: $title).accessibilityIdentifier("availability.title")
                        Button("带入对话") {
                            guard selected.start > now else {
                                self.selected = nil
                                reading = .expired
                                return
                            }
                            use(request(for: selected, title: title.trimmingCharacters(in: .whitespacesAndNewlines)))
                            dismiss()
                        }.disabled(title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || title.utf8.count > 240)
                    }
                }
                switch reading {
                case .idle:
                    Button(todayFor == nil ? "读取明日日历" : "读取今日日历") { Task { await load() } }
                        .accessibilityIdentifier("availability.read")
                case .loading:
                    ProgressView("正在读取日历")
                case .denied:
                    InlineNotice(text: "小皮目前无法读取日历。你可以在系统设置中允许访问。")
                        .accessibilityIdentifier("availability.denied")
                    Button("打开系统设置") {
                        if let address = URL(string: UIApplication.openSettingsURLString) { openURL(address) }
                    }
                    Button("重新检查") { Task { await load() } }
                case .failed:
                    InlineNotice(text: "这次未能读取日历。")
                    Button("重试") { Task { await load() } }
                case .expired:
                    InlineNotice(text: "可用时段已变化，请重新选择。")
                    Button("重新读取日历") { Task { await load() } }
                case .loaded(let slots, let upcoming):
                    if todayFor != nil {
                        Section("接下来的日程") {
                            if upcoming.isEmpty { Text("今天没有后续日程。").foregroundStyle(AppStyle.secondaryText) }
                            ForEach(upcoming.indices, id: \.self) { Text(upcoming[$0]) }
                        }
                    }
                    Section(displayDay.formatted(date: .abbreviated, time: .omitted) + " · 可用空档") {
                        if slots.isEmpty { Text("08:00 至 22:00 没有至少 30 分钟的可用空档。") }
                        ForEach(slots, id: \.start) { interval in
                            Button {
                                selected = interval
                            } label: {
                                let start = interval.start.formatted(date: .omitted, time: .shortened)
                                let end = interval.end.formatted(date: .omitted, time: .shortened)
                                Label(start + "–" + end, systemImage: "clock")
                            }.accessibilityIdentifier("availability.slot")
                        }
                    }
                }
                if let todayFor {
                    Group {
                        TodaySteps()
                        TodayReminders(identity: todayFor)
                    }.id(calendar.startOfDay(for: displayDay))
                }
            }
            .navigationTitle(todayFor == nil ? "明日空档" : "今日概览")
            .onChange(of: scene) { _, phase in
                if phase == .background {
                    reading = .idle
                    selected = nil
                }
            }
            .onReceive(NotificationCenter.default.publisher(for: UIApplication.significantTimeChangeNotification)) { _ in
                displayDay = now
                selected = nil
                reading = .idle
            }
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } } }
        }
    }

    private func load() async {
        reading = .loading
        let now = self.now
        guard let day = calendar.date(byAdding: .day, value: todayFor == nil ? 1 : 0, to: calendar.startOfDay(for: now)),
              let dayEnd = calendar.date(byAdding: .day, value: 1, to: day),
              let from = calendar.date(bySettingHour: 8, minute: 0, second: 0, of: day),
              let until = calendar.date(bySettingHour: 22, minute: 0, second: 0, of: day), from < until else {
            reading = .failed
            return
        }
        displayDay = day
        #if UI_TESTING
        let fixture = ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_AVAILABILITY"]
        if fixture == "denied" {
            reading = .denied
            return
        }
        if fixture == "busy" {
            reading = .loaded(freeIntervals(in: DateInterval(start: from, end: until), busy: [
                DateInterval(start: from, duration: 3600),
                DateInterval(start: from.addingTimeInterval(1800), duration: 5400)
            ]), ["08:00 · 合成晨会", "08:30 · 合成讨论"])
            return
        }
        #endif
        do {
            let store = EKEventStore()
            let authorized = EKEventStore.authorizationStatus(for: .event) == .fullAccess
            let access = authorized ? true : try await store.requestFullAccessToEvents()
            guard case .loading = reading, calendar.isDate(now, inSameDayAs: self.now) else {
                reading = .idle
                return
            }
            guard access else {
                reading = .denied
                return
            }
            let today = todayFor != nil
            let predicate = store.predicateForEvents(withStart: today ? now : from, end: today ? dayEnd : until, calendars: nil)
            let events = store.events(matching: predicate).filter { $0.status != .canceled && $0.startDate != nil && $0.endDate != nil }
            let upcoming = today ? events.filter { $0.startDate >= now && $0.startDate < dayEnd }
                .sorted { $0.startDate < $1.startDate }.prefix(2).map {
                    $0.startDate.formatted(date: .omitted, time: .shortened) + " · " + ($0.title ?? "日程")
                } : []
            let busy = events.compactMap { event -> DateInterval? in
                guard event.availability != .free, let start = event.startDate, let end = event.endDate, start < end else { return nil }
                return DateInterval(start: start, end: end)
            }
            // The draft carries minute precision. Keep today's proposed start in the future.
            let nextMinute = Date(timeIntervalSince1970: (floor(self.now.timeIntervalSince1970 / 60) + 1) * 60)
            let start = min(until, max(from, nextMinute))
            reading = .loaded(freeIntervals(in: DateInterval(start: start, end: until), busy: busy), upcoming)
        } catch {
            reading = EKEventStore.authorizationStatus(for: .event) == .denied ? .denied : .failed
        }
    }

    private func freeIntervals(in window: DateInterval, busy: [DateInterval]) -> [DateInterval] {
        let threshold: TimeInterval = 30 * 60
        let blocks = busy.compactMap { $0.intersection(with: window) }.sorted { $0.start < $1.start }
        var cursor = window.start
        var slots: [DateInterval] = []
        for block in blocks {
            if block.start.timeIntervalSince(cursor) >= threshold {
                slots.append(DateInterval(start: cursor, end: block.start))
            }
            // A draft formatted to minutes must never round back into an occupied interval.
            cursor = max(cursor, Date(timeIntervalSince1970: ceil(block.end.timeIntervalSince1970 / 60) * 60))
        }
        if window.end.timeIntervalSince(cursor) >= threshold { slots.append(DateInterval(start: cursor, end: window.end)) }
        return slots
    }

    private func request(for interval: DateInterval, title: String) -> String {
        let formatter = DateFormatter()
        formatter.calendar = Calendar(identifier: .gregorian)
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = calendar.timeZone
        formatter.dateFormat = "yyyy-MM-dd"
        let date = formatter.string(from: interval.start)
        formatter.dateFormat = "HH:mm"
        let start = formatter.string(from: interval.start)
        let end = formatter.string(from: interval.start.addingTimeInterval(30 * 60))
        return "请帮我创建日程，日期：\(date)；开始：\(start)；结束：\(end)；时区：\(calendar.timeZone.identifier)；标题：「\(title)」"
    }
}
