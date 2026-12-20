import Foundation
import Identity
import SwiftUI

struct DigestRequest {
    let conversation = UUID()
    let message = UUID()
    let sources: [UUID]
    let instruction: String

    var payload: [String: Any] {
        ["client_conversation_id": conversation.uuidString.lowercased(),
         "client_message_id": message.uuidString.lowercased(),
         "source_conversation_ids": sources.map { $0.uuidString.lowercased() },
         "content": instruction]
    }
}

struct ConversationDigest: View {
    @ObservedObject var chat: ConversationStore
    let didStart: () -> Void
    @State private var selected: [UUID] = []
    @State private var instruction = "按来源列出已完成、待办和待确认的事项。"
    @State private var submitted: DigestRequest?
    @State private var sending = false
    @State private var error: String?
    @FocusState private var editing: Bool

    private var sources: [ConversationItem] {
        chat.list.filter { $0.digestSourceCount == nil && $0.preview != nil }
    }
    private var content: String { instruction.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var valid: Bool {
        !selected.isEmpty && !content.isEmpty && content.unicodeScalars.count <= 500 &&
            selected.allSatisfy { id in sources.contains { $0.id == id } }
    }

    var body: some View {
        Form {
            Section {
                TextField("整理要求", text: $instruction, axis: .vertical)
                    .lineLimit(2...6).focused($editing).accessibilityIdentifier("digest.instruction")
                if content.unicodeScalars.count > 500 {
                    Text("请将要求精简到 500 字以内。").foregroundStyle(AppStyle.secondaryText)
                }
            } footer: {
                Text("小皮会用每个对话最近 6 条消息的节选整理一份清单。只读取你选中的内容，不创建提醒或写入日历。")
            }
            Section {
                ForEach(sources) { item in
                    Button {
                        if let index = selected.firstIndex(of: item.id) { selected.remove(at: index) }
                        else if selected.count < 3 { selected.append(item.id) }
                    } label: {
                        HStack(spacing: 12) {
                            Image(systemName: selected.contains(item.id) ? "checkmark.circle.fill" : "circle")
                                .font(.title3).accessibilityHidden(true)
                            VStack(alignment: .leading, spacing: 4) {
                                Text(item.title ?? "未命名对话").foregroundStyle(.primary).lineLimit(2)
                                if let date = item.updatedAtMs {
                                    Text(Date(timeIntervalSince1970: Double(date) / 1000), format: .dateTime.month().day().hour().minute())
                                        .font(.caption).foregroundStyle(AppStyle.secondaryText)
                                }
                            }
                            Spacer()
                        }.frame(minHeight: 44).contentShape(Rectangle())
                    }
                    .disabled(selected.count == 3 && !selected.contains(item.id))
                    .accessibilityValue(selected.contains(item.id) ? "已选" : "未选")
                    .accessibilityIdentifier("digest.source")
                }
                if chat.hasMoreConversations && !chat.conversationListState.hasPageRetry {
                    Button("加载更多对话") { Task { await chat.loadMoreConversations() } }
                        .disabled(chat.conversationListState.isLoading)
                }
                ListLoadFeedback(state: chat.conversationListState, isEmpty: sources.isEmpty && !chat.hasMoreConversations,
                                 retry: { more in Task { await chat.loadConversations(more: more) } }) {
                    Text("还没有可以整理的对话。先和小皮聊几句吧。").foregroundStyle(AppStyle.secondaryText)
                }
            } header: {
                Text("选择 1 到 3 个对话，已选 \(selected.count) 个")
            } footer: {
                Text("整理会保存在单独的对话里，可以继续补充要求。清除任一来源的历史，也会清除这份整理。")
            }
            if let error { Section { InlineNotice(text: error) } }
        }
        .navigationTitle("整理对话").navigationBarTitleDisplayMode(.inline)
        .task {
            if chat.list.isEmpty { await chat.refreshList() }
        }
        .scrollDismissesKeyboard(.interactively)
        .toolbar {
            ToolbarItem(placement: .confirmationAction) {
                if sending { ProgressView() }
                else {
                    Button("开始整理") { Task { await send() } }
                        .disabled(!valid).accessibilityIdentifier("digest.start")
                }
            }
        }
        .safeAreaInset(edge: .bottom, spacing: 0) {
            if editing { KeyboardDoneBar { editing = false } }
        }
        .disabled(sending).interactiveDismissDisabled(sending).navigationBarBackButtonHidden(sending)
    }

    private func send() async {
        guard valid, !sending else { return }
        sending = true
        defer { sending = false }
        editing = false
        error = nil
        let request = submitted.flatMap { $0.sources == selected && $0.instruction == content ? $0 : nil }
            ?? DigestRequest(sources: selected, instruction: content)
        submitted = request
        do {
            try await chat.startDigest(request)
            didStart()
        } catch {
            switch (error as? IdentityError)?.status {
            case 404, 409, 422:
                self.error = "所选内容已变化或不可用，请返回重新选择。"
            default:
                self.error = "暂时无法确认是否已受理。保留原选择重试，或返回历史会话查看。"
            }
        }
    }
}
