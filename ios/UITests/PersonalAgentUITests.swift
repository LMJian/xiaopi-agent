import XCTest
import UIKit

private extension XCUIElement {
    // XCTest schedules its first poll about a second later, even for controls
    // already on screen. Keep the full wait for asynchronous transitions.
    func appears(within timeout: TimeInterval) -> Bool {
        exists || waitForExistence(timeout: timeout)
    }
}

final class PersonalAgentUITests: XCTestCase {
    private var app = XCUIApplication()
    private var controlURL = ""

    override func setUpWithError() throws {
        continueAfterFailure = false
        guard let address = ProcessInfo.processInfo.environment["UI_G02_URL"],
              let control = ProcessInfo.processInfo.environment["UI_CONTROL_URL"],
              let subject = ProcessInfo.processInfo.environment["UI_APPLE_SUBJECT"] else {
            throw XCTSkip("Run scripts/check-ui.py with the disposable production-server fixture")
        }
        controlURL = control
        app.launchEnvironment["UI_APPLE_CONTROL_URL"] = control
        app.launchEnvironment["UI_APPLE_SUBJECT"] = subject
        app.launchEnvironment["PERSONAL_AGENT_UI_HEALTH"] = "empty"
        app.launch()
        let login = app.textFields["login.address"]
        let home = app.tabBars.buttons["对话"]
        if !home.exists && !login.exists {
            let ready = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in login.exists || home.exists }, object: nil)
            XCTAssertEqual(XCTWaiter.wait(for: [ready], timeout: 15), .completed)
        }
        if login.exists {
            replace(login, with: address)
            tap("login.apple")
        }
        XCTAssertTrue(home.appears(within: 15))
    }

    override func tearDownWithError() throws {
        if (testRun?.failureCount ?? 0) > 0 {
            capture("失败现场")
            let tree = XCTAttachment(string: app.debugDescription)
            tree.name = "失败控件树"
            tree.lifetime = .keepAlways
            add(tree)
        }
    }

    func testAppleAccountProfileShowsSignedInIdentity() throws {
        tab("我的")
        tap("账号与连接")
        XCTAssertTrue(app.staticTexts["已连接 Apple 账号"].appears(within: 10))
        try waitForCount("active_apple_identities", minimum: 1, maximum: 1)
    }

    func testLogoutDuringForegroundCheck() throws {
        tab("我的")
        tap("账号与连接")
        XCTAssertTrue(app.staticTexts["已连接 Apple 账号"].appears(within: 10))
        let prior = try fixtureCount("held_accounts")
        try control("/network", body: ["state": "hold-account"])
        defer { try? control("/network", body: ["state": "online"]) }
        XCUIDevice.shared.press(.home)
        app.activate()
        try waitForCount("held_accounts", minimum: prior + 1)
        XCTAssertFalse(app.buttons["删除账号与数据"].isEnabled)
        tap("退出登录")
        tap("退出登录")
        XCTAssertTrue(app.tabBars.buttons["我的"].waitForNonExistence(timeout: 5))
        try control("/network", body: ["state": "online"])
        XCTAssertTrue(app.buttons["login.apple"].appears(within: 12))
        XCTAssertFalse(app.tabBars.buttons["对话"].exists)
    }

    func testClearHistoryRemovesQueuedMessageBeforeReconnect() throws {
        send("Synthetic history for local deletion.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        let before = try fixtureCount("user_messages")
        try control("/network", body: ["state": "block-messages"])
        defer { try? control("/network", body: ["state": "online"]) }
        let queued = "Do not send after clearing this history."
        send(queued)
        XCTAssertTrue(app.staticTexts["待同步"].appears(within: 5))
        tap("对话选项")
        tap("清除对话历史")
        tap("清除历史")
        XCTAssertTrue(app.staticTexts["小皮在这里"].appears(within: 8))
        try control("/network", body: ["state": "online"])
        send("Synthetic message in the new context.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        XCTAssertFalse(app.staticTexts[queued].exists)
        XCTAssertEqual(try fixtureCount("user_messages"), before + 1)
    }

    func testFirstMessageValidationKeepsDraft() throws {
        let conversationCount = try fixtureCount("conversations")
        app.terminate()
        app.launchArguments.append("--ui-test-oversized-first-draft")
        app.launch()
        let input = field("chat.input")
        let invalid = String(repeating: "a", count: 8193)
        XCTAssertTrue(input.appears(within: 8))
        XCTAssertEqual(input.value as? String, invalid)
        tap("chat.send")
        XCTAssertTrue(app.staticTexts["消息最多可包含 8192 个字符。"].appears(within: 5))
        XCTAssertEqual(input.value as? String, invalid)
        XCTAssertEqual(try fixtureCount("conversations"), conversationCount)
        let corrected = "帮我安排一个轻松的散步计划"
        tap(corrected)
        XCTAssertEqual(input.value as? String, corrected)
        tap("chat.send")
        XCTAssertTrue(app.staticTexts[corrected].appears(within: 10))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        XCTAssertEqual(try fixtureCount("conversations"), conversationCount + 1)
    }

    func testLargestTextCanStartConversation() throws {
        let example = "帮我安排一个轻松的散步计划"
        let normalHeight = app.buttons[example].frame.height
        app.terminate()
        app.launchArguments += ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"]
        app.launch()
        let button = app.buttons[example]
        XCTAssertTrue(button.appears(within: 12))
        XCTAssertGreaterThan(button.frame.height, normalHeight)
        tap(example)
        field("chat.input").tap()
        verifyKeyboardDismissal("最大辅助字号下的输入框")
        let send = app.buttons["chat.send"]
        XCTAssertTrue(send.isHittable)
        XCTAssertGreaterThanOrEqual(send.frame.width, 44)
        XCTAssertGreaterThanOrEqual(send.frame.height, 44)
        XCTAssertEqual(field("chat.input").value as? String, example)
        capture("最大辅助字号下编辑示例")
        send.tap()
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
    }

    func testInitialListFailuresOfferRetry() throws {
        let emptyTitles = ["还没有对话", "有合适的建议时，我会告诉你", "创建后可查看四个周期，以及无更新、跳过或失败的原因。"]
        func checkFailedRead(_ emptyTitle: String) throws {
            let retry = app.buttons["重试"]
            XCTAssertTrue(retry.appears(within: 8))
            XCTAssertFalse(app.staticTexts[emptyTitle].exists)
            try control("/network", body: ["state": "online"])
            retry.tap()
            XCTAssertTrue(retry.waitForNonExistence(timeout: 8))
            XCTAssertTrue(app.staticTexts["正在加载"].waitForNonExistence(timeout: 8))
            XCTAssertFalse(retry.exists)
        }
        defer { try? control("/network", body: ["state": "online"]) }
        try control("/network", body: ["state": "offline"])
        tap("历史会话")
        try checkFailedRead(emptyTitles[0])
        tap("关闭")
        try control("/network", body: ["state": "offline"])
        tab("建议")
        try checkFailedRead(emptyTitles[1])
        try control("/network", body: ["state": "offline"])
        tab("任务")
        tap("长期目标")
        try checkFailedRead(emptyTitles[2])
    }

    func testFilteredTasksShowOlderPausedTask() throws {
        try control("/task-status-pagination")
        defer { try? control("/task-status-pagination-clear") }
        tab("任务")
        let paused = app.buttons["tasks.row.90000000-0000-4000-8000-000000000001"]
        let active = app.buttons["tasks.row.90000000-0000-4000-8000-000000000034"]
        let olderActive = app.buttons["tasks.row.90000000-0000-4000-8000-000000000002"]
        let more = app.buttons["加载更多任务"]
        XCTAssertTrue(active.appears(within: 8))
        XCTAssertFalse(paused.exists)
        XCTAssertFalse(olderActive.exists)
        for _ in 0..<14 {
            if more.exists && more.isHittable { break }
            app.swipeUp()
        }
        XCTAssertTrue(more.exists && more.isHittable)
        defer { try? control("/network", body: ["state": "online"]) }
        try control("/network", body: ["state": "offline"])
        more.tap()
        let retry = app.buttons["重试"]
        XCTAssertTrue(retry.appears(within: 8))
        XCTAssertFalse(more.exists)
        try control("/network", body: ["state": "online"])
        retry.tap()
        XCTAssertTrue(olderActive.appears(within: 8))

        let pausedFilter = app.buttons["已暂停"]
        for _ in 0..<14 {
            if pausedFilter.exists && pausedFilter.isHittable { break }
            app.swipeDown()
        }
        tap("已暂停")
        XCTAssertTrue(paused.appears(within: 8))
        XCTAssertFalse(active.exists)
        XCTAssertFalse(app.staticTexts["没有已暂停的任务"].exists)
        capture("已暂停分类首屏")
    }

    @MainActor
    func testConversationVoiceOverAnnouncesSpeakers() throws {
        guard #available(iOS 27.0, *) else { throw XCTSkip("System VoiceOver testing requires iOS 27") }
        let question = "Please make a simple walking plan."
        send(question)
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        dismissKeyboard()
        let voiceOver = XCUIDevice.shared.voiceOverService
        try voiceOver.enable()
        defer { try? voiceOver.disable() }
        XCTAssertTrue(voiceOver.isEnabled)
        var speech: [String] = []
        defer {
            let transcript = XCTAttachment(string: speech.joined(separator: "\n"))
            transcript.name = "VoiceOver 对话朗读"
            transcript.lifetime = .keepAlways
            add(transcript)
        }
        if let current = try? voiceOver.currentSpeech() { speech.append(current.utterance) }
        for _ in 0..<24 {
            if let next = try? voiceOver.moveForward() { speech.append(next.utterance) }
            if speech.contains(where: { $0.contains(question) && $0.contains("你") }),
               speech.contains(where: { $0.contains("从轻松的安排开始") && $0.contains("小皮") }) { break }
        }
        XCTAssertTrue(speech.contains { $0.contains(question) && $0.contains("你") }, "User message lacked sender in system speech")
        XCTAssertTrue(speech.contains { $0.contains("从轻松的安排开始") && $0.contains("小皮") }, "Reply lacked sender in system speech")
    }

    func testMemoryReadabilityAndActionsInDarkAppearance() throws {
        send("Please remember this readable memory preference.")
        waitForAssistant()
        tab("我的")
        tap("小皮记住的事")
        tap("查看并确认")
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts["已生效"].appears(within: 8))
        try checkMemoryAppearance(dark: false)
        app.terminate()
        app.launchArguments.append("--ui-test-dark")
        app.launch()
        XCTAssertTrue(app.tabBars.buttons["我的"].appears(within: 12))
        tab("我的")
        tap("小皮记住的事")
        XCTAssertTrue(app.staticTexts["已生效"].appears(within: 8))
        try checkMemoryAppearance(dark: true)
        for name in ["编辑", "查看来源", "删除"] {
            let button = app.buttons[name].firstMatch
            XCTAssertGreaterThanOrEqual(button.frame.height, 44, name)
            XCTAssertGreaterThanOrEqual(button.frame.width, 44, name)
        }
        switchOn("选入导出")
        let selected = app.buttons["导出已选（1条）"]
        XCTAssertTrue(selected.appears(within: 5))
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["当前确认内容"].appears(within: 8))
        capture("记忆来源深色")
        tap("关闭")
        tap("删除")
        app.sheets.buttons["删除"].tap()
        XCTAssertTrue(app.staticTexts["已生效"].waitForNonExistence(timeout: 8))
        XCTAssertTrue(selected.waitForNonExistence(timeout: 5))
    }

    private func checkMemoryAppearance(dark: Bool) throws {
        // A successful appearance request alone can still yield two light screenshots.
        let screen = app.screenshot()
        let attachment = XCTAttachment(screenshot: screen)
        attachment.name = dark ? "记忆深色" : "记忆浅色"
        attachment.lifetime = .keepAlways
        add(attachment)
        let image = try XCTUnwrap(screen.image.cgImage)
        let gray = try XCTUnwrap(CGContext(data: nil, width: 1, height: 1, bitsPerComponent: 8, bytesPerRow: 1,
                                           space: CGColorSpaceCreateDeviceGray(), bitmapInfo: CGImageAlphaInfo.none.rawValue))
        gray.interpolationQuality = .high
        gray.draw(image, in: CGRect(x: 0, y: 0, width: 1, height: 1))
        let brightness = try XCTUnwrap(gray.data).load(as: UInt8.self)
        XCTAssertEqual(brightness < 128, dark, "Unexpected memory screen brightness: \(brightness)")
    }

    func testAppleAuthorizationCancellationAndRetry() throws {
        tab("我的")
        tap("账号与连接")
        tap("退出登录")
        tap("退出登录")
        XCTAssertTrue(app.buttons["login.apple"].appears(within: 10))
        var target = try XCTUnwrap(URLComponents(string: try XCTUnwrap(
            ProcessInfo.processInfo.environment["UI_G02_URL"])))
        target.host = "localhost"
        let customAddress = try XCTUnwrap(target.string)
        replace(app.textFields["login.address"], with: customAddress)
        try control("/apple-authorization-mode", body: ["state": "cancel"])
        defer { try? control("/apple-authorization-mode", body: ["state": "authorize"]) }
        tap("login.apple")
        XCTAssertTrue(app.staticTexts["正在同步"].waitForNonExistence(timeout: 10))
        XCTAssertTrue(app.textFields["login.address"].exists)
        XCTAssertEqual(app.textFields["login.address"].value as? String,
                       customAddress)
        XCTAssertFalse(app.tabBars.buttons["对话"].exists)
        XCTAssertFalse(app.staticTexts["身份同步失败，请重试。"].exists)
        capture("取消Apple授权后保留登录页")
        try control("/apple-authorization-mode", body: ["state": "authorize"])
        tap("login.apple")
        XCTAssertTrue(app.tabBars.buttons["对话"].appears(within: 15))
        capture("重新Apple授权后进入首页")
    }

    func testOfflineLogoutCanConnectAnotherService() throws {
        tab("我的")
        tap("账号与连接")
        tap("退出登录")
        try control("/network", body: ["state": "offline"])
        defer { try? control("/network", body: ["state": "online"]) }
        tap("退出登录")
        let pending = app.staticTexts["已停止使用本地身份，等待服务端确认退出。"]
        XCTAssertTrue(pending.appears(within: 8))
        let disconnect = app.buttons["login.disconnect"]
        XCTAssertTrue(disconnect.appears(within: 5))
        disconnect.tap()
        tap("取消")
        XCTAssertTrue(pending.exists)
        XCTAssertFalse(app.textFields["login.address"].exists)

        disconnect.tap()
        tap("清除本机登录并继续")
        let address = app.textFields["login.address"]
        XCTAssertTrue(address.appears(within: 8))
        XCTAssertEqual(address.value as? String, "https://43.143.59.152")
        capture("离线退出后恢复新服务登录表单")

        try control("/network", body: ["state": "online"])
        let env = ProcessInfo.processInfo.environment
        replace(address, with: try XCTUnwrap(env["UI_G02_URL"]))
        tap("login.apple")
        XCTAssertTrue(app.tabBars.buttons["对话"].appears(within: 15))
        capture("明确断开旧登录后重新登录成功")
    }

    func testApprovalPaginationReachesOriginalDecision() throws {
        send("「合成日历安排」 2027-01-02 20:00 to 20:15 UTC create calendar.")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        try control("/approval-pagination")
        defer { try? control("/approval-pagination-clear") }
        tap("待确认事项")
        let more = app.buttons["approval.loadMore"]
        for _ in 0..<12 {
            if more.exists && more.isHittable { break }
            app.swipeUp()
        }
        XCTAssertTrue(more.appears(within: 5))
        XCTAssertTrue(more.isHittable)
        more.tap()
        let target = app.buttons["approval.00000000-0000-4000-8000-000000000001"]
        XCTAssertTrue(target.appears(within: 10))
        for _ in 0..<3 {
            if target.isHittable { break }
            app.swipeUp()
        }
        XCTAssertTrue(target.isHittable)
        target.tap()
        tap("允许")
        XCTAssertTrue(target.waitForNonExistence(timeout: 10))
        try waitForCount("ready_calendar", minimum: 1)
        try control("/calendar-unknown")
        try waitForCount("calendar_unknown", minimum: 1)
        tap("关闭")
        tab("任务")
        tap("合成日历安排")
        tap("日历执行与结果核对")
        XCTAssertTrue(app.buttons["已查看系统日历，登记核对结果"].appears(within: 10))
        tap("已查看系统日历，登记核对结果")
        let note = field("calendar.resolution.note")
        XCTAssertTrue(note.appears(within: 5))
        replace(note, with: "Synthetic scoped reconciliation beyond the first history page.")
        tap("未写入")
        try waitForCount("calendar_unknown", minimum: 0, maximum: 0)
        try control("/approval-pagination-clear")
        try waitForCount("pending_approvals", minimum: 0, maximum: 0)
        XCTAssertTrue(app.staticTexts["已登记核对结果。"].appears(within: 8))
        for section in ["等待确认", "待设备执行", "此设备的日历操作"] {
            XCTAssertFalse(app.staticTexts[section].exists)
        }
        capture("第二页审批与目标操作核对")
        tap("关闭")
        back()
        tab("对话")
    }

    func testCancelResponseUpdatesConversation() throws {
        send("Reply slowly so I can cancel this run.")
        dismissKeyboard()
        try waitForCount("running_main", minimum: 1)
        tap("对话选项")
        tap("重新同步")
        let runID = cancelVisibleReply()
        try waitForCount("latest_main_canceled", minimum: 1)
        let canceled = app.descendants(matching: .any)["chat.run." + runID + ".canceled"].firstMatch
        XCTAssertTrue(canceled.appears(within: 8))
    }

    func testCompleteExistingBusinessJourney() throws {
        capture("对话首页")
        send("Please make a simple walking plan.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        dismissKeyboard()
        capture("真实流式对话结果")
        tap("历史会话")
        XCTAssertTrue(app.staticTexts["之前聊过的事"].appears(within: 5))
        tap("关闭")

        send("Please remember to give three points first.")
        waitForAssistant()
        dismissKeyboard()
        tab("我的")
        tap("小皮记住的事")
        XCTAssertTrue(app.staticTexts["待你确认"].appears(within: 10))
        tap("查看并确认")
        let memory = app.textViews["memory.content"]
        XCTAssertTrue(memory.appears(within: 5))
        replace(memory, with: "Start with three points.")
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts["已生效"].appears(within: 8))
        XCTAssertTrue(app.staticTexts["Start with three points."].exists)
        capture("记忆确认与编辑")
        back()

        tab("任务")
        tap("创建提醒")
        let instruction = field("task.instruction")
        XCTAssertTrue(instruction.appears(within: 6))
        replace(instruction, with: "UI stretch reminder")
        tap("确认创建提醒")
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS 'UI stretch reminder'")).firstMatch.appears(within: 8))
        try control("/precise-task-limits")
        let taskID = try openFixtureTask("UI stretch reminder")
        XCTAssertTrue(app.staticTexts["任务详情"].appears(within: 5))
        XCTAssertTrue(app.staticTexts["允许迟到, 1 分钟"].appears(within: 8))
        capture("任务详情与完整条件")
        tap("编辑提醒")
        let edit = field("task.edit.instruction")
        XCTAssertTrue(edit.appears(within: 5))
        replace(edit, with: "UI stretch reminder updated")
        tap("保存修改")
        XCTAssertTrue(app.staticTexts["UI stretch reminder updated"].appears(within: 8))
        try waitForCount("precise_limits_preserved", minimum: 1)
        tap("暂停任务")
        XCTAssertTrue(app.staticTexts["已暂停"].appears(within: 7))
        tap("恢复任务")
        XCTAssertTrue(app.buttons["暂停任务"].appears(within: 8))
        tap("task.checkDeviceRule")
        try control("/matched-event", body: ["task_id": taskID])
        try waitForCount("completed_tasks", minimum: 1)
        app.swipeDown()
        back()
        capture("任务管理与事件完成")

        tab("建议")
        tap("任务回顾设置")
        switchOn("任务回顾")
        switchOn("已完成的任务")
        switchOn("我确认的记忆")
        let published = try fixtureCount("published_suggestions")
        tap("试运行已保存的规则")
        XCTAssertTrue(app.staticTexts["topic.preview.example"].appears(within: 6))
        XCTAssertFalse(app.staticTexts["topic.preview.reason"].exists)
        back()
        tap("确认并保存授权")
        XCTAssertTrue(app.staticTexts["已保存。"].appears(within: 8))
        tap("试运行已保存的规则")
        XCTAssertTrue(app.staticTexts["topic.preview.reason"].appears(within: 6))
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label MATCHES %@", "已完成任务 [1-5] 项")).firstMatch.exists)
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label MATCHES %@", "已确认偏好 [1-4] 条")).firstMatch.exists)
        XCTAssertFalse(app.staticTexts["topic.preview.example"].exists)
        XCTAssertEqual(try fixtureCount("published_suggestions"), published)
        capture("已保存规则的只读试运行")
        back()
        back()
        try control("/topic-due")
        try waitForCount("published_suggestions", minimum: published + 1)
        tap("刷新建议")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "结合已确认偏好")).firstMatch.appears(within: 10))
        capture("持久建议与反馈入口")
        tap("本次提供的偏好")
        XCTAssertTrue(app.staticTexts["Start with three points."].appears(within: 6))
        XCTAssertTrue(app.buttons["管理偏好"].exists)
        capture("本次建议实际提供的偏好")
        back()
        let beforeQuote = try fixtureCount("assistant_messages")
        tap("接着问")
        XCTAssertTrue(app.buttons["移除引用"].appears(within: 8))
        XCTAssertEqual(try fixtureCount("assistant_messages"), beforeQuote)
        send("Continue this suggestion")
        XCTAssertTrue(app.staticTexts["已根据引用的建议继续安排。"].appears(within: 12))
        XCTAssertFalse(app.buttons["移除引用"].exists)
        capture("带着建议在原会话追问")
        back()
        tap("反馈")
        tap("有用")

        tab("我的")
        tap("隐私与授权")
        tap("撤回这项授权")
        tap("确认撤回")
        XCTAssertTrue(app.staticTexts["当前没有启用的主动授权"].appears(within: 8))
        capture("授权撤回")
        tab("建议")
        tap("本次提供的偏好")
        XCTAssertTrue(app.staticTexts["memory.references.unavailable"].appears(within: 6))
        XCTAssertFalse(app.staticTexts["Start with three points."].exists)
        back()
        tab("我的")
        back()
        tap("小皮记住的事")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["当前确认内容"].appears(within: 8))
        tap("联网查看原始消息")
        XCTAssertTrue(app.staticTexts["Please remember to give three points first."].appears(within: 8))
        back()
        tap("关闭")
        tap("删除")
        app.sheets.buttons["删除"].tap()
        XCTAssertTrue(app.staticTexts["从你的偏好开始"].appears(within: 8))
        capture("记忆来源与删除")
        back()
        tap("健康与定位")
        XCTAssertTrue(app.buttons["device-rules.check"].appears(within: 5))
        tap("device-rules.check")
        capture("设备监听入口")
        back()
        tap("日历与通知")
        XCTAssertTrue(app.buttons["开启结果通知"].appears(within: 5) || app.buttons["关闭结果通知"].exists)
        back()
        tap("帮助与诊断")
        tap("端侧能力测试")
        XCTAssertTrue(app.buttons["检查今天的步数是否可见"].appears(within: 5))
        capture("端侧诊断入口")
        back(); back()

        tab("对话")
        send("「合成日历安排」 2026-12-01 09:00 to 09:15 Asia/Shanghai create calendar.")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tap("待确认事项")
        tap("刷新待处理事项")
        tapApproval()
        tap("允许")
        try waitForCount("ready_calendar", minimum: 1)
        try control("/calendar-unknown")
        try waitForCount("calendar_unknown", minimum: 1)
        tap("刷新待处理事项")
        XCTAssertTrue(app.buttons["已查看系统日历，登记核对结果"].appears(within: 12))
        tap("已查看系统日历，登记核对结果")
        XCTAssertTrue(app.staticTexts["合成日历安排"].exists)
        let note = field("calendar.resolution.note")
        XCTAssertTrue(note.appears(within: 5))
        XCTAssertFalse(app.buttons["已写入"].isEnabled)
        replace(note, with: "  ")
        XCTAssertFalse(app.buttons["未写入"].isEnabled)
        let explanation = "Synthetic reconciliation after a lost result."
        replace(note, with: explanation)
        defer { try? control("/network", body: ["state": "online"]) }
        try control("/network", body: ["state": "offline"])
        tap("已写入")
        let failure = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "503")).firstMatch
        XCTAssertTrue(failure.appears(within: 8))
        XCTAssertEqual(note.value as? String, explanation)
        try control("/network", body: ["state": "online"])
        try control("/calendar-resolution-version-bump")
        tap("已写入")
        let refreshResolution = app.buttons["刷新核对状态"]
        XCTAssertTrue(refreshResolution.appears(within: 8))
        XCTAssertFalse(app.buttons["已写入"].isEnabled)
        XCTAssertEqual(note.value as? String, explanation)
        tap("刷新核对状态")
        XCTAssertTrue(refreshResolution.waitForNonExistence(timeout: 8))
        XCTAssertEqual(note.value as? String, explanation)
        tap("已写入")
        try waitForCount("calendar_success", minimum: 1)
        XCTAssertTrue(app.staticTexts["已登记核对结果。"].appears(within: 8))
        capture("日历未知结果核对")
        tap("关闭")

        send("Reply slowly so I can cancel this run.")
        dismissKeyboard()
        try waitForCount("running_main", minimum: 1)
        tap("对话选项")
        tap("重新同步")
        let runID = cancelVisibleReply()
        try waitForCount("canceled_runs", minimum: 1)
        try waitForCount("latest_main_canceled", minimum: 1)
        let canceled = app.descendants(matching: .any)["chat.run." + runID + ".canceled"].firstMatch
        XCTAssertTrue(canceled.appears(within: 8))
        try control("/network", body: ["state":"offline"])
        send("Please keep this queued message until reconnect.")
        dismissKeyboard()
        XCTAssertTrue(app.staticTexts["待同步"].appears(within: 5))
        capture("离线消息保留")
        try control("/network", body: ["state":"online"])
        tap("对话选项")
        tap("重新同步")
        expectation(for: NSPredicate(format: "exists == false"), evaluatedWith: app.staticTexts["待同步"])
        waitForExpectations(timeout: 10)
        capture("重连后消息提交")
        app.terminate(); app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].appears(within: 12))
        capture("Keychain 与冷启动恢复")
        tab("我的")
        tap("账号与连接")
        tap("退出登录")
        try control("/network", body:["state":"offline"])
        tap("退出登录")
        XCTAssertTrue(app.staticTexts["已停止使用本地身份，等待服务端确认退出。"].appears(within: 8))
        try control("/network", body:["state":"online"])
        tap("重试同步")
        XCTAssertTrue(app.buttons["login.apple"].appears(within: 12))
        capture("离线退出与重连撤销")
    }

    func testLongConversationCanLoadAndContinue() throws {
        try control("/long-conversation")
        tab("对话")
        tap("历史会话")
        tap("长会话回归")
        let latest = app.staticTexts["长历史最后一条"]
        XCTAssertTrue(latest.appears(within: 45))
        XCTAssertTrue(latest.isHittable)
        capture("长会话定位到最后一条")
        let input = "Synthetic message after a long history"
        send(input)
        dismissKeyboard()
        XCTAssertTrue(app.staticTexts[input].appears(within: 12))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 20))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].isHittable)
    }

    func testEarlierMessagesAndReturnToLatest() throws {
        try control("/paged-conversation")
        tap("历史会话")
        tap("分段会话回归")
        let latest = app.staticTexts["长历史最后一条"]
        XCTAssertTrue(latest.appears(within: 12))
        XCTAssertTrue(latest.isHittable)
        let earlier = app.buttons["显示更早的消息"]
        for _ in 0..<5 where !earlier.isHittable { app.swipeDown() }
        XCTAssertTrue(earlier.isHittable)
        earlier.tap()
        let first = app.staticTexts["分段会话回归"]
        XCTAssertTrue(first.appears(within: 8))
        app.swipeDown()
        XCTAssertTrue(first.isHittable)
        tap("回到最新")
        XCTAssertTrue(latest.isHittable)
        tap("历史会话")
        let search = app.searchFields.firstMatch
        XCTAssertTrue(search.appears(within: 6))
        search.tap()
        search.typeText("分段会话回归")
        tap("history.hit")
        // The original row already exists behind the search sheet. Wait for
        // dismissal and the scroll to finish within the same deadline.
        let located = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            !search.exists && first.exists && first.isHittable && first.value as? String == "你"
        }, object: nil)
        XCTAssertEqual(XCTWaiter.wait(for: [located], timeout: 8), .completed)
        capture("历史搜索定位原消息")
    }

    func testNewConversationFromTaskDetailCanSend() throws {
        tab("任务")
        tap("创建提醒")
        let instruction = field("task.instruction")
        XCTAssertTrue(instruction.appears(within: 8))
        replace(instruction, with: "Review navigation reminder")
        verifyKeyboardDismissal("提醒内容输入")
        XCTAssertEqual(instruction.value as? String, "Review navigation reminder")
        tap("确认创建提醒")
        tap("Review navigation reminder")
        XCTAssertTrue(app.staticTexts["任务详情"].appears(within: 8))
        app.swipeUp()
        tap("打开相关对话")
        tap("对话选项")
        tap("新建对话")

        let text = "Synthetic message in the newly created conversation"
        let input = field("chat.input")
        XCTAssertTrue(input.appears(within: 8))
        send(text)
        dismissKeyboard()
        XCTAssertNotEqual(input.value as? String, text, "Sending must clear the active conversation's composer")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        capture("关联对话新建后发送成功")

        app.terminate(); app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].appears(within: 12))
        tap("历史会话")
        tap(text)
        XCTAssertTrue(app.staticTexts[text].appears(within: 8))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 8))
        capture("新会话消息冷启动后补读成功")
    }

    func testNextTaskContinuationPersistsConflictAndReapproval() throws {
        send("「合成日历安排」 2027-01-02 20:00 to 20:15 UTC create calendar.")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tab("任务")
        tap("合成日历安排")
        tap("task.continue")
        try control("/network", body: ["state":"offline"])
        send("只改标题为“续办合成标题” create calendar")
        dismissKeyboard()
        XCTAssertTrue(app.staticTexts["待同步"].appears(within: 8))
        app.terminate()
        try control("/task-version-bump")
        try control("/network", body: ["state":"online"])
        app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].appears(within: 12))
        tap("历史会话")
        tap("「合成日历安排」 2027-01-02 20:00 to 20:15 UTC create calendar.")
        XCTAssertTrue(app.staticTexts["任务状态已变化，原请求已保留"].appears(within: 15))
        tap("刷新任务状态")
        tap("按当前状态重新提交")
        try waitForCount("continued_tasks", minimum: 1)
        try waitForCount("pending_approvals", minimum: 1)
        try waitForCount("extended_calendar_deadlines", minimum: 0, maximum: 0)
        tap("审批与设备")
        tap("刷新待处理事项")
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", "续办合成标题")).firstMatch.appears(within: 10))
        capture("续办离线重启冲突与新审批")
        tap("续办合成标题")
        let denyButtons = app.buttons.matching(identifier: "拒绝")
        let attempt = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            denyButtons.allElementsBoundByIndex.contains(where: \.isHittable)
        }, object: nil)
        XCTAssertEqual(XCTWaiter.wait(for: [attempt], timeout: 8), .completed)
        let denial = try XCTUnwrap(denyButtons.allElementsBoundByIndex.first(where: \.isHittable))
        let pending = try fixtureCount("pending_approvals")
        denial.tap()
        try waitForCount("pending_approvals", minimum: pending - 1, maximum: pending - 1)
        tap("关闭")
        tab("任务")
        tap("续办合成标题")
        tap("task.timeline")
        XCTAssertTrue(app.staticTexts["任务已建立"].appears(within: 8))
        for label in ["已受理续办", "你已拒绝"] {
            let row = app.staticTexts[label]
            let timeline = app.scrollViews.firstMatch
            for _ in 0..<6 {
                if row.exists && row.isHittable { break }
                timeline.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.75)).press(forDuration: 0.05,
                    thenDragTo: timeline.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.42)))
            }
            XCTAssertTrue(row.exists && row.isHittable, "Missing timeline event \(label)")
        }
        capture("任务时间线区分续办审批与实际结果")
    }

    func testConversationDigestCanResumeAndLosesClearedSource() throws {
        let source = "Reading notes for the winter plan"
        send(source)
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        tap("历史会话")
        tap("digest.open")
        let instruction = field("digest.instruction")
        XCTAssertTrue(instruction.appears(within: 8))
        let draft = instruction.value as? String
        instruction.tap()
        verifyKeyboardDismissal("整理要求输入")
        XCTAssertEqual(instruction.value as? String, draft)
        let first = app.buttons["digest.source"].firstMatch
        XCTAssertTrue(first.appears(within: 8))
        XCTAssertTrue(first.label.contains(source))
        XCTAssertFalse(app.buttons["digest.start"].isEnabled)
        first.tap()
        capture("选择整理来源")
        tap("digest.start")
        let result = app.staticTexts["本次整理完成，已列出合成阅读计划。"]
        XCTAssertTrue(result.appears(within: 15))
        tab("任务")
        tab("对话")
        XCTAssertTrue(result.appears(within: 10))
        tap("历史会话")
        tap("整理 · 1 个来源")
        send("仅列书名")
        let followup = app.staticTexts["补充整理完成，保留三本书名。"]
        XCTAssertTrue(followup.appears(within: 15))
        capture("同一整理会话补问")
        tab("任务")
        tap("tasks.activity")
        let entry = app.buttons.matching(identifier: "activity.digest-v1").firstMatch
        XCTAssertTrue(entry.appears(within: 8))
        XCTAssertTrue(entry.label.contains("整理对话"))
        capture("执行动态按结果分组")
        entry.tap()
        XCTAssertTrue(followup.appears(within: 10))
        back()
        back()
        tab("对话")
        tap("历史会话")
        tap(source)
        XCTAssertTrue(app.staticTexts[source].appears(within: 8))
        tap("对话选项")
        tap("清除对话历史")
        tap("清除历史")
        XCTAssertTrue(app.staticTexts[source].waitForNonExistence(timeout: 10))
        tap("历史会话")
        tap("整理 · 1 个来源")
        XCTAssertTrue(app.staticTexts["整理历史已清除，请从历史会话重新选择来源。"].appears(within: 10))
        XCTAssertFalse(result.exists)
        XCTAssertFalse(followup.exists)
    }

    func testPersonalProfileCorrection() throws {
        send("Please remember this synthetic coffee preference.")
        waitForAssistant()
        tab("我的")
        tap("小皮记住的事")
        tap("查看并确认")
        let original = "Coffee after lunch."
        let updated = "Coffee before lunch."
        replace(app.textViews["memory.content"], with: original)
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts[original].appears(within: 8))
        tap("个人画像")
        XCTAssertTrue(app.staticTexts["饮食"].appears(within: 6))
        tap("查看来源，" + original)
        XCTAssertTrue(app.staticTexts["当前确认内容"].appears(within: 8))
        XCTAssertTrue(app.staticTexts[original].exists)
        tap("关闭")
        tap("纠正，" + original)
        replace(app.textViews["memory.content"], with: updated)
        XCTAssertTrue(app.staticTexts[original].exists)
        capture("个人画像修改前后逐条核对")
        tap("保存修改")
        XCTAssertTrue(app.buttons["纠正，" + updated].appears(within: 8))
        XCTAssertFalse(app.staticTexts[original].exists)
    }

    func testNextMemorySourcesReadAndUnavailable() throws {
        let original = "Please remember this source boundary preference."
        send(original)
        waitForAssistant()
        dismissKeyboard()
        tab("我的")
        tap("小皮记住的事")
        tap("查看并确认")
        let text = app.textViews["memory.content"]
        replace(text, with: "Confirmed source boundary preference.")
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts["已生效"].appears(within: 8))
        tab("对话")
        tap("对话选项")
        tap("新建对话")
        send("Apply my confirmed source boundary preference.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].appears(within: 15))
        tap("message.memoryReferences")
        XCTAssertTrue(app.staticTexts["Confirmed source boundary preference."].appears(within: 8))
        capture("回复的偏好依据")
        back()
        tab("我的")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["当前确认内容"].appears(within: 8))
        XCTAssertTrue(app.staticTexts["Confirmed source boundary preference."].exists)
        tap("联网查看原始消息")
        XCTAssertTrue(app.staticTexts[original].appears(within: 8))
        capture("记忆当前确认内容与原始来源分开")
        back()
        tap("关闭")
        try control("/source-tombstone")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["原始来源当前不可访问。"].appears(within: 8))
        XCTAssertFalse(app.buttons["联网查看原始消息"].exists)
        XCTAssertTrue(app.staticTexts["Confirmed source boundary preference."].exists)
        capture("来源清除后不返回原消息定位")
        tap("关闭")
    }

    func testNextReadonlyGoalAndMemoryExport() throws {
        send("「合成日历安排」 2027-01-03 10:00 to 10:15 Asia/Shanghai create calendar.")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tap("待确认事项")
        tap("刷新待处理事项")
        tapApproval()
        tap("允许")
        tap("刷新待处理事项")
        let calendar = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.command.'")).firstMatch
        XCTAssertTrue(calendar.appears(within: 10))
        let previousCalendarSuccesses = try fixtureCount("calendar_success")
        calendar.tap()
        tap("写入")
        allowCalendarWriteIfPrompted()
        XCTAssertTrue(app.staticTexts["已写入并回传"].appears(within: 12))
        try waitForCount("calendar_success", minimum: previousCalendarSuccesses + 1, maximum: previousCalendarSuccesses + 1)
        tap("关闭")
        try waitForCount("review_ready_tasks", minimum: 1)
        send("Please remember this export preview preference.")
        waitForAssistant()
        dismissKeyboard()
        tab("我的")
        tap("小皮记住的事")
        tap("查看并确认")
        replace(app.textViews["memory.content"], with: "Synthetic export preview content.")
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts["Synthetic export preview content."].appears(within: 8))
        tap("导出全部已确认记忆")
        switchOn("export.confirm")
        tap("export.generate")
        let preview = app.staticTexts["export.preview"]
        XCTAssertTrue(preview.appears(within: 10))
        XCTAssertTrue(preview.label.contains("Synthetic export preview content."))
        capture("已确认记忆同步导出纯文本预览")
        tap("export.share")
        let close = app.buttons["Close"].firstMatch
        if close.appears(within: 5) { close.tap() }
        else if app.buttons["关闭"].firstMatch.exists { app.buttons["关闭"].firstMatch.tap() }
        else { app.swipeDown() }
        expectation(for: NSPredicate(format: "exists == false"), evaluatedWith: app.staticTexts["export.preview"])
        waitForExpectations(timeout: 8)
        capture("取消分享后清除临时预览")
        try control("/export-hold")
        tap("export.generate")
        try waitForCount("held_exports", minimum: 1)
        back()
        tab("我的")
        tap("账号与连接")
        tap("退出登录")
        tap("退出登录")
        XCTAssertTrue(app.buttons["login.apple"].appears(within: 10))
        try control("/export-release")
        let environment = ProcessInfo.processInfo.environment
        replace(app.textFields["login.address"], with: try XCTUnwrap(environment["UI_G02_URL"]))
        tap("login.apple")
        XCTAssertTrue(app.tabBars.buttons["对话"].appears(within: 12))
        capture("导出下载途中退出后丢弃迟到响应")
        tab("任务")
        tap("长期目标")
        tap("创建四周回顾")
        switchOn("goal.authorize")
        tap("确认创建四周回顾")
        tap("连续四周做周回顾")
        XCTAssertTrue(app.staticTexts["已结束 0/4 期 · 已发布 0 份总结"].appears(within: 8))
        capture("四周目标授权与固定周期")
        tap("暂停目标")
        tap("确认更改")
        XCTAssertTrue(app.buttons["恢复目标"].appears(within: 8))
        tap("恢复目标")
        tap("确认更改")
        XCTAssertTrue(app.buttons["暂停目标"].appears(within: 8))
        try control("/goal-due")
        back()
        tap("连续四周做周回顾")
        let reason = app.staticTexts["本期没有符合范围的新结果。"]
        for _ in 0..<4 { if reason.exists { break }; app.swipeDown() }
        XCTAssertTrue(reason.appears(within: 12))
        capture("四周目标无更新与独立周期进度")
        try control("/goal-due", body: ["facts":"include"])
        back()
        tap("连续四周做周回顾")
        tap("查看本期总结")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "第 2 周回顾")).firstMatch.appears(within: 10))
        capture("四周目标复核已验证任务后发布原生消息")
        back()
        app.swipeUp()
        for name in ["暂停目标", "取消并撤销授权"] {
            let button = app.buttons[name]
            XCTAssertTrue(button.appears(within: 8), name)
            XCTAssertGreaterThanOrEqual(button.frame.height, 44, name)
            XCTAssertGreaterThanOrEqual(button.frame.width, 44, name)
        }
        tap("取消并撤销授权")
        tap("确认撤销授权")
        for _ in 0..<4 { app.swipeDown() }
        XCTAssertTrue(app.staticTexts["已结束 4/4 期 · 已发布 1 份总结"].appears(within: 8))
        capture("目标取消后释放授权并结束剩余周期")
    }

    func testNextReminderPausedEditAndRetryCompute() throws {
        tab("任务")
        tap("创建提醒")
        replace(field("task.instruction"), with: "UI independent shared-rule reminder")
        tap("确认创建提醒")
        tap("创建提醒")
        replace(field("task.instruction"), with: "UI retry reminder")
        tap("确认创建提醒")
        let taskID = try openFixtureTask("UI retry reminder")
        tap("暂停任务")
        XCTAssertTrue(app.staticTexts["已暂停"].appears(within: 8))
        tap("编辑提醒")
        replace(field("task.edit.instruction"), with: "UI retry reminder edited")
        tap("保存修改")
        XCTAssertTrue(app.staticTexts["UI retry reminder edited"].appears(within: 8))
        XCTAssertTrue(app.staticTexts["已暂停"].exists)
        capture("暂停中编辑保留暂停状态")
        tap("恢复任务")
        XCTAssertTrue(app.buttons["暂停任务"].appears(within: 8))
        tap("task.checkDeviceRule")
        try control("/fail-next-reminder", body: ["task_id": taskID])
        try control("/matched-event", body: ["task_id": taskID])
        try waitForCount("failed_reminders", minimum: 1)
        try waitForCount("independent_event_completed", minimum: 1)
        back()
        let attention = app.staticTexts["需要你处理"]
        XCTAssertTrue(attention.appears(within: 8))
        let retryRows = app.buttons.matching(identifier: "tasks.row." + taskID.lowercased())
        XCTAssertTrue(retryRows.firstMatch.appears(within: 8))
        XCTAssertEqual(retryRows.count, 1, "A retryable task must appear only once")
        tap("UI retry reminder edited")
        let retryCheck = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '可在下方重新执行'")).firstMatch
        XCTAssertTrue(retryCheck.appears(within: 8))
        tap("重新执行失败的提醒")
        tap("重新执行")
        try waitForCount("retried_reminders", minimum: 1)
        back()
        tap("已结束")
        tap("UI independent shared-rule reminder")
        let independentTrigger = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.deviceTrigger' AND label == %@", "提醒消息已发布")).firstMatch
        XCTAssertTrue(independentTrigger.appears(within: 8))
        back()
        tap("UI retry reminder edited")
        let trigger = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.deviceTrigger' AND label == %@",
            "提醒消息已发布")).firstMatch
        XCTAssertTrue(trigger.appears(within: 8))
        capture("真实计算故障后原事件显示重算成功并发布")
    }

    func testCalendarLocalRescheduleAndRemoval() throws {
        let prior = try fixtureCount("calendar_success")
        send("「合成日历安排」 2027-01-08 09:00 to 09:15 Asia/Shanghai create calendar.")
        dismissKeyboard()
        tap("确认日程")
        let write = app.buttons["写入日历"]
        XCTAssertTrue(write.appears(within: 12))
        let access = app.buttons["允许后续改期与撤销"]
        if access.exists {
            tap("允许后续改期与撤销")
            allowCalendarWriteIfPrompted(fullAccess: true)
            XCTAssertTrue(access.waitForNonExistence(timeout: 10))
        }
        tap("写入日历")
        try waitForCount("calendar_success", minimum: prior + 1, maximum: prior + 1)
        let manage = app.buttons["改期或撤销"]
        XCTAssertTrue(manage.appears(within: 12))
        tap("改期或撤销")
        XCTAssertFalse(app.buttons["预览改期"].isEnabled)
        tap("顺延 30 分钟")
        tap("预览改期")
        tap("确认改期")
        XCTAssertTrue(app.staticTexts["已在本机改期"].appears(within: 8))
        tap("改期或撤销")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS '9:30' AND label CONTAINS '9:45'")).firstMatch.appears(within: 8))
        tap("撤销这条日程")
        tap("取消")
        XCTAssertTrue(app.alerts.firstMatch.waitForNonExistence(timeout: 4))
        XCTAssertTrue(app.buttons["撤销这条日程"].isHittable)
        XCTAssertFalse(app.staticTexts["已从系统日历撤销"].exists)
        tap("撤销这条日程")
        tap("确认撤销")
        XCTAssertTrue(app.staticTexts["已从系统日历撤销"].appears(within: 8))
        XCTAssertFalse(manage.exists)
        XCTAssertFalse(write.exists)
        XCTAssertEqual(try fixtureCount("calendar_success"), prior + 1)
        capture("日程改期与撤销保留首次写入结果")
    }

    func testCalendarDraftCanBeCompletedAndEdited() throws {
        let before = try fixtureCount("pending_approvals")
        let messages = try fixtureCount("assistant_messages")
        let written = try fixtureCount("calendar_success")
        send("请创建日程「跨午夜回归日程」 2027-01-06 23:00-24:00")
        dismissKeyboard()
        try waitForCount("assistant_messages", minimum: messages + 1)
        XCTAssertEqual(try fixtureCount("pending_approvals"), before)
        tap("补充日程")
        XCTAssertTrue(app.datePickers["calendar.draft.start"].exists)
        XCTAssertTrue(app.datePickers["calendar.draft.end"].exists)
        let zone = field("calendar.draft.zone")
        replace(zone, with: "Asia/Shanghai")
        dismissKeyboard()
        tap("提交日程信息")
        try waitForCount("pending_approvals", minimum: before + 1)
        tap("编辑日程")
        replace(field("calendar.approval.title"), with: "跨午夜回归日程已编辑")
        tap("允许")
        tap("写入日历")
        allowCalendarWriteIfPrompted()
        try waitForCount("calendar_success", minimum: written + 1, maximum: written + 1)
        let status = app.staticTexts.matching(NSPredicate(format: "identifier == 'chat.action.status' AND label == '已写入日历'")).firstMatch
        XCTAssertTrue(status.appears(within: 12))
        XCTAssertFalse(app.buttons["写入日历"].exists)
        capture("跨午夜日程在原对话补充、编辑及写入")
    }

    func testConversationReminderCanBeEditedAndConfirmed() throws {
        send("请创建聊天提醒")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tab("任务")
        XCTAssertTrue(app.staticTexts["需要你处理"].appears(within: 8))
        XCTAssertTrue(app.staticTexts["合成聊天提醒"].exists)
        tab("对话")
        let pending = try fixtureCount("pending_approvals")
        tap("1 分钟后提醒我")
        let system = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let prompt = system.alerts.containing(NSPredicate(format: "label CONTAINS[c] 'Notifications' OR label CONTAINS '通知'")).firstMatch
        if prompt.appears(within: 3) {
            acceptPermission(prompt, matching: NSPredicate(format: "label == 'Allow' OR label == '允许'"))
        }
        let notice = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'approval.followupStatus' AND label CONTAINS '已设置'")).firstMatch
        XCTAssertTrue(notice.appears(within: 8))
        tap("1 分钟后提醒我")
        XCTAssertTrue(notice.appears(within: 8))
        XCTAssertEqual(try fixtureCount("pending_approvals"), pending)
        // Cold launch reuses a real queued request to exercise the same routing as a notification tap.
        // It does not wait for delivery or claim a physical lock-screen interaction.
        app.terminate()
        app.launchArguments.append("--ui-open-pending-approval")
        app.launch()
        XCTAssertTrue(app.navigationBars["待确认事项"].appears(within: 12))
        XCTAssertTrue(app.buttons["确认或编辑提醒"].appears(within: 8))
        XCTAssertTrue(app.staticTexts["合成聊天提醒"].exists)
        XCTAssertEqual(try fixtureCount("pending_approvals"), pending)
        capture("本机审批提醒冷启动核对原请求")
        tap("关闭")
        tap("历史会话")
        tap("请创建聊天提醒")
        tap("确认或编辑提醒")
        replace(field("task.instruction"), with: "用户编辑后的聊天提醒")
        dismissKeyboard()
        tap("task.create")
        let saved = app.staticTexts.matching(NSPredicate(format: "identifier == 'chat.action.status' AND label == '提醒已创建'")).firstMatch
        XCTAssertTrue(saved.appears(within: 12))
        tab("任务")
        XCTAssertTrue(app.staticTexts["用户编辑后的聊天提醒"].appears(within: 12))
        capture("待处理事项与对话中编辑后的提醒")
    }

    func testReplyRetryKeepsOriginalUserMessage() throws {
        try control("/reply-mode", body: ["state": "interrupted"])
        defer { try? control("/reply-mode", body: ["state": "normal"]) }
        let message = "恢复回复的合成请求"
        let replies = try fixtureCount("assistant_messages")
        send(message)
        let retry = app.buttons["chat.recover.retry_reply"]
        XCTAssertTrue(retry.appears(within: 20))
        XCTAssertEqual(app.staticTexts.matching(identifier: message).count, 1)
        capture("回复失败显示在原消息下")
        try control("/reply-mode", body: ["state": "normal"])
        retry.tap()
        try waitForCount("assistant_messages", minimum: replies + 1, maximum: replies + 1)
        XCTAssertTrue(retry.waitForNonExistence(timeout: 12))
        XCTAssertEqual(app.staticTexts.matching(identifier: message).count, 1)
    }

    func testReminderWeeklyAndDeparture() throws {
        let title = "Synthetic weekly schedule"
        tab("任务")
        tap("创建提醒")
        tap("task.trigger")
        tap("按时间")
        replace(field("task.instruction"), with: title)
        dismissKeyboard()
        tap("task.schedule.recurrence")
        tap("每周自选")
        XCTAssertFalse(app.buttons["task.create"].isEnabled)
        for day in [1, 3, 5] {
            let button = app.buttons["task.schedule.day.\(day)"]
            XCTAssertFalse(button.isSelected)
            tap("task.schedule.day.\(day)")
            XCTAssertTrue(button.isSelected)
            XCTAssertGreaterThanOrEqual(button.frame.height, 44)
            XCTAssertGreaterThanOrEqual(button.frame.width, 44)
        }
        capture("每周多选与选中标识")
        // The form defaults to one hour from now, which may fall outside Monday/Wednesday/Friday.
        if !app.buttons["task.create"].isEnabled {
            let weekday = Calendar.current.component(.weekday, from: Date.now.addingTimeInterval(3600))
            tap("task.schedule.day.\((weekday + 5) % 7 + 1)")
        }
        let preview = app.staticTexts["task.schedule.preview"]
        XCTAssertTrue(preview.appears(within: 5))
        XCTAssertTrue(preview.label.contains("接下来 3 次提醒"))
        tap("确认创建提醒")
        tap(title)
        XCTAssertTrue(app.staticTexts["task.nextReminder"].appears(within: 10))
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS '每周一'")).firstMatch.exists)
        tap("取消任务")
        tap("取消任务")

        app.terminate()
        app.launchEnvironment["PERSONAL_AGENT_UI_DEPARTURE"] = "work"
        app.launch()
        let events = try fixtureCount("departure_events")
        let results = try fixtureCount("departure_results")
        tab("任务")
        tap("创建提醒")
        tap("task.trigger")
        tap("离开地点")
        let departure = "Synthetic departure"
        replace(field("task.instruction"), with: departure)
        dismissKeyboard()
        XCTAssertFalse(app.buttons["task.create"].isEnabled)
        tap("task.departure.place")
        tap("公司")
        tap("确认创建提醒")
        tap(departure)
        tap("task.checkDeviceRule")
        tap("设备诊断")
        XCTAssertEqual(try fixtureCount("departure_events"), events)
        tap("模拟两次离开")
        try waitForCount("departure_results", minimum: results + 1, maximum: results + 1)
        XCTAssertEqual(try fixtureCount("departure_events"), events + 1)
        tap("task.checkDeviceRule")
        XCTAssertTrue(app.staticTexts["提醒消息已发布"].appears(within: 12))
        tap("取消任务")
        tap("取消任务")
        app.launchEnvironment.removeValue(forKey: "PERSONAL_AGENT_UI_DEPARTURE")
    }

    func testDailyAssistantTimedReminderAndGoalProgress() throws {
        let count = try fixtureCount("timed_reminder_results")
        let manual = try fixtureCount("goal_manual_marks")
        let linked = try fixtureCount("goal_linked_tasks")
        let title = "Synthetic timed reminder"
        tab("任务")
        tap("创建提醒")
        tap("task.trigger")
        tap("按时间")
        tap("task.schedule.recurrence")
        tap("每天")
        replace(field("task.instruction"), with: title)
        dismissKeyboard()
        tap("确认创建提醒")
        try waitForCount("timed_reminders", minimum: 1)
        tap(title)
        XCTAssertTrue(app.staticTexts["等待提醒时间"].appears(within: 10))
        XCTAssertTrue(app.staticTexts["task.nextReminder"].exists)
        tap("暂停任务")
        XCTAssertTrue(app.staticTexts["已暂停"].appears(within: 10))
        tap("恢复任务")
        XCTAssertTrue(app.staticTexts["等待提醒时间"].appears(within: 10))
        back()

        let goals = app.buttons["长期目标"]
        XCTAssertTrue(goals.appears(within: 8))
        XCTAssertTrue(goals.isHittable)
        goals.tap()
        tap("创建四周回顾")
        switchOn("goal.authorize")
        switchOn("goal.trackProgress")
        replace(app.textFields["goal.progressTitle"], with: "Synthetic activity goal")
        dismissKeyboard()
        tap("确认创建四周回顾")
        try control("/goal-current-week")
        tap("连续四周做周回顾")
        XCTAssertTrue(app.staticTexts["Synthetic activity goal"].appears(within: 10))
        let beforeDraft = try fixtureCount("timed_reminders")
        tap("为下一步设置提醒")
        XCTAssertTrue(app.descendants(matching: .any)["task.schedule.first"].firstMatch.appears(within: 6))
        XCTAssertEqual(field("task.instruction").value as? String, "继续推进「Synthetic activity goal」")
        XCTAssertTrue(app.buttons["task.create"].isEnabled)
        capture("目标提醒草稿等待确认")
        tap("关闭")
        XCTAssertTrue(app.buttons["goal.linkTasks"].appears(within: 6))
        XCTAssertEqual(try fixtureCount("timed_reminders"), beforeDraft)
        XCTAssertEqual(try fixtureCount("goal_linked_tasks"), linked)
        tap("goal.linkTasks")
        switchOn(title)
        tap("保存")
        try waitForCount("goal_linked_tasks", minimum: linked + 1, maximum: linked + 1)
        tap("goal.recordProgress")
        try waitForCount("goal_manual_marks", minimum: manual + 1, maximum: manual + 1)

        try control("/scheduled-reminder-due")
        try waitForCount("timed_reminder_results", minimum: count + 1, maximum: count + 1)
        back()
        tap("连续四周做周回顾")
        XCTAssertTrue(app.staticTexts["本周 2 / 3 次"].appears(within: 12))
        XCTAssertTrue(app.staticTexts["手动记录 1 次 · 提醒发布 1 次 · 日历写入 0 次"].exists)
        XCTAssertTrue(app.staticTexts["提醒发布会计入进展，不代表你已完成目标。"].exists)
        let checkpoint = app.descendants(matching: .any)["goal.checkpoint.1"].firstMatch
        XCTAssertTrue(checkpoint.appears(within: 8))
        XCTAssertTrue(checkpoint.label.contains("手动记录 1 / 3 次 · 待达标"))
        tap("goal.editCheckpoint.1")
        let wheel = app.pickerWheels.firstMatch
        XCTAssertTrue(wheel.appears(within: 8))
        wheel.adjust(toPickerWheelValue: "1 次")
        tap("保存检查点")
        let reached = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            checkpoint.exists && checkpoint.label.contains("手动记录 1 / 1 次 · 已达标")
        }, object: nil)
        XCTAssertEqual(XCTWaiter.wait(for: [reached], timeout: 10), .completed)
        XCTAssertTrue(app.staticTexts["本周进展共 2 条"].exists)
        tap("进展来源")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "手动记录")).firstMatch.appears(within: 8))
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "提醒已发布")).firstMatch.exists)
        capture("定时提醒及两类目标进展来源")
        tap("取消并撤销授权")
        tap("确认撤销授权")
        back()
        back()

        tap(title)
        let next = app.descendants(matching: .any)["task.nextReminder"].firstMatch
        XCTAssertTrue(next.appears(within: 8))
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "查看原始结果")).firstMatch.appears(within: 8))
        let firstLabel = next.label
        let firstValue = next.value as? String
        try control("/scheduled-reminder-due", body: ["subsequent": "true"])
        try waitForCount("timed_reminder_results", minimum: count + 2, maximum: count + 2)
        let reads = try fixtureCount("task_detail_reads")
        tap("task.refresh")
        try waitForCount("task_detail_reads", minimum: reads + 1)
        let newer = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            next.exists && (next.label != firstLabel || (next.value as? String) != firstValue)
        }, object: nil)
        wait(for: [newer], timeout: 8)
        capture("重复提醒在原详情页刷新到下一次执行")
    }

    func testDailyAssistantHealthCompletions() throws {
        let count = try fixtureCount("health_reminder_results")
        func install(_ kind: String, fixture: String, title: String, expected: Int) throws {
            app.terminate()
            app.launchEnvironment["PERSONAL_AGENT_UI_COMPLETION"] = fixture
            app.launch()
            tab("任务")
            tap("创建提醒")
            tap("task.trigger")
            tap(kind)
            replace(field("task.instruction"), with: title)
            dismissKeyboard()
            tap("确认创建提醒")
            try waitForCount("health_reminder_results", minimum: expected, maximum: expected)
            tap(title)
            XCTAssertTrue(app.staticTexts["提醒消息已发布"].appears(within: 12))
            tap("立即检查")
            try waitForCount("health_reminder_results", minimum: expected, maximum: expected)
            tap("取消任务")
            tap("取消任务")
        }
        try install("训练结束", fixture: "workout", title: "Synthetic workout", expected: count + 1)
        try install("主睡眠结束", fixture: "sleep", title: "Synthetic sleep", expected: count + 2)
        app.terminate()
        app.launchEnvironment.removeValue(forKey: "PERSONAL_AGENT_UI_COMPLETION")
        app.launch()
    }

    func testOverviewTodayDraftAndPrivacy() throws {
        let initial = try fixtureCount("calendar_tasks")
        func open(_ mode: String) {
            app.terminate()
            app.launchEnvironment["PERSONAL_AGENT_UI_AVAILABILITY"] = mode
            app.launchEnvironment["PERSONAL_AGENT_UI_HEALTH"] = "723"
            app.launch()
            tab("对话")
            tap("今日概览")
            tap("availability.read")
        }
        open("denied")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "无法读取日历")).firstMatch.appears(within: 8))
        XCTAssertTrue(app.staticTexts["今天已读到 723 步。"].appears(within: 8))
        tap("关闭")
        open("busy")
        XCTAssertTrue(app.staticTexts["08:00 · 合成晨会"].appears(within: 8))
        capture("今日概览和可用空档")
        let slot = app.buttons["availability.slot"].firstMatch
        XCTAssertTrue(slot.appears(within: 8))
        slot.tap()
        replace(app.textFields["availability.title"], with: "散步")
        dismissKeyboard()
        tap("带入对话")
        let text = try XCTUnwrap(field("chat.input").value as? String)
        XCTAssertTrue(text.contains("开始：10:00") && text.contains("标题：「散步」"))
        XCTAssertFalse(text.contains("合成晨会") || text.contains("723"))
        XCTAssertEqual(try fixtureCount("calendar_tasks"), initial)
    }

    func testDailyAssistantCalendarAvailability() throws {
        let initial = try fixtureCount("calendar_tasks")
        let written = try fixtureCount("calendar_success")
        func open(_ mode: String) {
            app.terminate()
            app.launchEnvironment["PERSONAL_AGENT_UI_AVAILABILITY"] = mode
            app.launch()
            tab("对话")
            if !app.buttons["对话选项"].exists {
                send("准备选择一个运动时间")
                dismissKeyboard()
            }
            tap("对话选项")
            tap("查看明日空档")
            tap("availability.read")
        }
        open("denied")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "无法读取日历")).firstMatch.appears(within: 8))
        tap("关闭")
        open("busy")
        let slot = app.buttons["availability.slot"].firstMatch
        XCTAssertTrue(slot.appears(within: 8))
        slot.tap()
        replace(app.textFields["availability.title"], with: "运动")
        dismissKeyboard()
        tap("带入对话")
        let input = field("chat.input")
        let prefilled = try XCTUnwrap(input.value as? String)
        XCTAssertTrue(prefilled.contains("开始：10:00"))
        XCTAssertTrue(prefilled.contains("结束：10:30"))
        XCTAssertEqual(try fixtureCount("calendar_tasks"), initial)
        XCTAssertTrue(prefilled.contains("标题：「运动」"))
        tap("chat.send")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        XCTAssertTrue(app.buttons["确认日程"].appears(within: 12))
        XCTAssertEqual(try fixtureCount("ready_calendar"), 0)
        tap("确认日程")
        tap("写入日历")
        allowCalendarWriteIfPrompted()
        try waitForCount("calendar_success", minimum: written + 1, maximum: written + 1)
        XCTAssertTrue(app.staticTexts["已写入日历"].appears(within: 12))
        capture("空档选择后经确认写入并回传")
    }

    func testDeviceRuleInspectionAndStableEventRetry() throws {
        func launchWithSteps(_ value: String) {
            app.terminate()
            app.launchEnvironment["PERSONAL_AGENT_UI_HEALTH"] = value
            app.launch()
            XCTAssertTrue(app.tabBars.buttons["任务"].appears(within: 12))
            tab("任务")
        }
        let title = "合成步数规则检查与恢复"
        launchWithSteps("empty")
        tap("创建提醒")
        let instruction = field("task.instruction")
        replace(instruction, with: title)
        dismissKeyboard()
        let home = app.switches["进入家附近"]
        XCTAssertTrue(home.appears(within: 8))
        home.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
        XCTAssertEqual(home.value as? String, "1")
        for _ in 0..<3 where !app.buttons["将当前位置设为家"].exists { app.swipeUp() }
        XCTAssertTrue(app.buttons["将当前位置设为家"].appears(within: 8))
        XCTAssertFalse(app.buttons["task.create"].isEnabled)
        for _ in 0..<3 where !home.isHittable { app.swipeDown() }
        home.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
        XCTAssertEqual(home.value as? String, "0")
        XCTAssertEqual(instruction.value as? String, title)
        tap("确认创建提醒")
        tap(title)
        tap("task.checkDeviceRule")
        tap("设备诊断")
        XCTAssertTrue(app.staticTexts["暂无可读步数"].appears(within: 12))
        let unavailable = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '可能没有样本或未授权'")).firstMatch
        XCTAssertTrue(unavailable.appears(within: 8))
        capture("没有可读样本时单独展示健康状态")

        launchWithSteps("1000")
        let row = app.buttons.matching(NSPredicate(format: "label CONTAINS %@ AND label CONTAINS %@", title, "今天")).firstMatch
        XCTAssertTrue(row.appears(within: 12))
        tap(title)
        tap("task.checkDeviceRule")
        tap("设备诊断")
        XCTAssertTrue(app.staticTexts["尚未达到目标"].appears(within: 12))

        try control("/device-event-retry", body: ["state": "enabled"])
        defer { try? control("/device-event-retry", body: ["state": "disabled"]) }
        launchWithSteps("9000")
        try waitForCount("device_receipt_rebased", minimum: 1, maximum: 1)
        try waitForCount("device_event_attempts", minimum: 2, maximum: 2)
        try waitForCount("device_event_same_id", minimum: 1, maximum: 1)
        tap("已结束")
        tap(title)
        let published = app.staticTexts.matching(NSPredicate(format: "identifier == 'task.deviceTrigger' AND label CONTAINS %@", "提醒消息已发布")).firstMatch
        XCTAssertTrue(published.appears(within: 12))
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '尚未确认设备展示'")).firstMatch.exists)
        let previouslyDisplayed = try fixtureCount("displayed_event_messages")
        tap("查看原始结果")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "提醒条件已满足")).firstMatch.appears(within: 12))
        try waitForCount("displayed_event_messages", minimum: previouslyDisplayed + 1)
        back()
        let displayed = app.staticTexts.matching(NSPredicate(format: "identifier == 'task.deviceTrigger' AND label CONTAINS %@", "提醒已在设备展示")).firstMatch
        XCTAssertTrue(displayed.appears(within: 12))
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '已回报展示'")).firstMatch.exists)
        capture("同一事件重试后可查到已发布的提醒")
    }

    func testSystemCalendarAndAccountDeletion() throws {
        let previousCalendarSuccesses = try fixtureCount("calendar_success")
        try control("/calendar-result-mode", body: ["state": "hold"])
        defer { try? control("/calendar-result-mode", body: ["state": "pass"]) }
        for (index, day) in ["01", "02"].enumerated() {
            send("「合成日历安排」 2026-12-\(day) 10:00 to 10:15 Asia/Shanghai create calendar.")
            dismissKeyboard()
            try waitForCount("pending_approvals", minimum: 1)
            tap("待确认事项")
            tap("刷新待处理事项")
            tapApproval()
            tap("允许")
            try waitForCount("ready_calendar", minimum: 1)
            tap("刷新待处理事项")
            let command = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.command.'")).firstMatch
            XCTAssertTrue(command.appears(within: 8))
            command.tap()
            tap("写入")
            if index == 0 { allowCalendarWriteIfPrompted() }
            let pending = app.staticTexts.matching(identifier: "已写入，待回传")
            let expectedCount = index + 1
            let writesArePending = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in pending.count == expectedCount }, object: nil)
            XCTAssertEqual(XCTWaiter.wait(for: [writesArePending], timeout: 12), .completed)
            if index == 0 { tap("关闭") }
        }
        XCTAssertEqual(try fixtureCount("calendar_success"), previousCalendarSuccesses)
        try control("/calendar-result-mode", body: ["state": "reject-latest"])
        tap("重试回传")
        try waitForCount("calendar_success", minimum: previousCalendarSuccesses + 1, maximum: previousCalendarSuccesses + 1)
        let uploadError = app.staticTexts["有结果未能回传，设备记录已保留。"]
        XCTAssertTrue(uploadError.appears(within: 8))
        XCTAssertTrue(app.staticTexts.matching(identifier: "已写入，待回传").firstMatch.exists)
        try control("/calendar-result-mode", body: ["state": "pass"])
        tap("重试回传")
        try waitForCount("calendar_success", minimum: previousCalendarSuccesses + 2, maximum: previousCalendarSuccesses + 2)
        XCTAssertTrue(uploadError.waitForNonExistence(timeout: 8))
        capture("EventKit 写入与服务端回传")
        tap("关闭")
        tab("我的")
        tap("账号与连接")
        tap("删除账号与数据")
        tap("删除账号")
        XCTAssertTrue(app.buttons["login.apple"].appears(within: 12))
        try waitForCount("active_users", minimum: 0, maximum: 0)
        try waitForCount("assistant_messages", minimum: 0, maximum: 0)
        capture("合成账号删除完成")
    }

    private func tapApproval() {
        let item = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'approval.'")).firstMatch
        XCTAssertTrue(item.appears(within: 8))
        item.tap()
    }

    private func allowCalendarWriteIfPrompted(fullAccess: Bool = false) {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let title = NSPredicate(format: "label CONTAINS[c] 'Calendar' OR label CONTAINS '日历'")
        let alert = springboard.alerts.containing(title).firstMatch
        guard alert.appears(within: fullAccess ? 8 : 5) else {
            if fullAccess { XCTFail("Missing full calendar access prompt") }
            return
        }
        let positive = fullAccess
            ? NSPredicate(format: "label CONTAINS[c] 'Full Access' OR label CONTAINS '完全访问' OR label CONTAINS '完整访问'")
            : NSPredicate(format: "label == 'Allow' OR label == 'Add Events Only' OR label == '允许' OR label == '仅添加日程'")
        acceptPermission(alert, matching: positive)
    }

    private func acceptPermission(_ alert: XCUIElement, matching positive: NSPredicate) {
        // SpringBoard can expose the button while the prompt is still animating.
        let allow = alert.buttons.matching(positive).firstMatch
        for _ in 0..<2 {
            guard alert.exists else { return }
            XCTAssertTrue(allow.exists && allow.isHittable && allow.isEnabled)
            allow.tap()
            if alert.waitForNonExistence(timeout: 3) { return }
        }
        XCTFail("Permission alert did not dismiss")
    }
    private func switchOn(_ label: String) {
        let control = app.switches[label]
        XCTAssertTrue(control.appears(within: 8))
        let ready = NSPredicate(format: "enabled == true")
        expectation(for: ready, evaluatedWith: control)
        waitForExpectations(timeout: 8)
        if (control.value as? String) == "0" {
            control.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
        }
        expectation(for: NSPredicate(format: "value == '1'"), evaluatedWith: control)
        waitForExpectations(timeout: 5)
    }
    private func field(_ identifier: String) -> XCUIElement {
        let textView = app.textViews[identifier]
        return textView.exists ? textView : app.textFields[identifier]
    }
    private func send(_ text: String) {
        let input = field("chat.input")
        XCTAssertTrue(input.appears(within: 6))
        replace(input, with: text)
        // Send directly from the focused composer. The keyboard tests cover
        // the separate Done action and verify that it dismisses the keyboard.
        let button = app.buttons["chat.send"]
        let ready = NSPredicate { _, _ in button.exists && button.isEnabled && button.isHittable }
        let visible = XCTNSPredicateExpectation(predicate: ready, object: nil)
        guard XCTWaiter.wait(for: [visible], timeout: 8) == .completed else {
            XCTFail("Send button did not become enabled and hittable")
            return
        }
        button.tap()
    }
    private func cancelVisibleReply() -> String {
        let cancellation = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'chat.cancel.'")).firstMatch
        XCTAssertTrue(cancellation.appears(within: 8))
        if !cancellation.isHittable {
            let latest = app.buttons["回到最新"]
            if latest.exists && latest.isHittable { latest.tap() }
            else { app.swipeUp() }
        }
        XCTAssertTrue(cancellation.isHittable)
        XCTAssertGreaterThanOrEqual(cancellation.frame.height, 44)
        let runID = String(cancellation.identifier.dropFirst("chat.cancel.".count))
        cancellation.tap()
        return runID
    }

    private func verifyKeyboardDismissal(_ screenshot: String) {
        let done = app.buttons["完成"].firstMatch
        XCTAssertTrue(done.appears(within: 5))
        XCTAssertTrue(done.isHittable)
        XCTAssertGreaterThanOrEqual(done.frame.height, 44)
        capture(screenshot)
        done.tap()
        XCTAssertTrue(done.waitForNonExistence(timeout: 5))
        XCTAssertTrue(app.keyboards.firstMatch.waitForNonExistence(timeout: 5))
    }
    private func dismissKeyboard() {
        guard app.keyboards.firstMatch.exists else { return }
        let done = app.buttons["完成"].firstMatch
        let visible = NSPredicate { _, _ in
            guard done.exists else { return false }
            let frame = done.frame
            return !frame.isEmpty && frame.minX.isFinite && frame.minY.isFinite && frame.intersects(self.app.frame)
        }
        let ready = XCTNSPredicateExpectation(predicate: visible, object: nil)
        if XCTWaiter.wait(for: [ready], timeout: 3) == .completed { done.tap() }
    }
    private func waitForAssistant() {
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format:"label CONTAINS %@", "已收到操作结果")).firstMatch.appears(within:15))
    }
    private func replace(_ element: XCUIElement, with value: String) {
        element.tap()
        let existing = element.value as? String ?? ""
        if !existing.isEmpty && existing != element.placeholderValue {
            // A multiline field may place the caret before its current text.
            // Triple-tap selects the current paragraph before replacing it.
            element.tap(withNumberOfTaps: 3, numberOfTouches: 1)
            element.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: existing.count))
        }
        element.typeText(value)
        if element.elementType != .secureTextField {
            XCTAssertEqual(element.value as? String, value)
        }
    }
    private func openFixtureTask(_ title: String) throws -> String {
        let prefix = "tasks.row."
        let row = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND label CONTAINS %@", prefix, title)).firstMatch
        XCTAssertTrue(row.appears(within: 8), "Missing task \(title)")
        let id = try XCTUnwrap(UUID(uuidString: String(row.identifier.dropFirst(prefix.count))))
        tap(title)
        return id.uuidString.lowercased()
    }

    private func tap(_ label: String) {
        let exact = app.buttons[label].firstMatch
        let element: XCUIElement
        if exact.exists {
            element = exact
        } else {
            element = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", label)).firstMatch
            XCTAssertTrue(element.appears(within: 8), "Missing button \(label)")
        }
        for _ in 0..<5 {
            if element.isHittable { break }
            app.swipeUp()
        }
        element.tap()
    }
    private func tab(_ label: String) {
        dismissKeyboard()
        let item = app.tabBars.buttons[label]
        XCTAssertTrue(item.appears(within: 5))
        item.tap()
        if !item.isSelected {
            let selected = XCTNSPredicateExpectation(predicate: NSPredicate(format: "selected == true"), object: item)
            XCTAssertEqual(XCTWaiter.wait(for: [selected], timeout: 5), .completed)
        }
    }
    private func back() {
        let buttons = app.navigationBars.buttons.allElementsBoundByIndex
        guard let button = buttons.first(where: \.isHittable) else { XCTFail("No navigation back button"); return }
        button.tap()
    }
    private func capture(_ name: String) {
        let attachment = XCTAttachment(screenshot: app.screenshot())
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }
    private func control(_ path: String, body: [String:String] = [:]) throws {
        var request = URLRequest(url: URL(string: controlURL + path)!)
        request.httpMethod = "POST"
        request.httpBody = try JSONSerialization.data(withJSONObject: body)
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        let done = expectation(description: path)
        var failure: Error?
        URLSession.shared.dataTask(with: request) { data, response, error in
            failure = error
            if let response = response as? HTTPURLResponse, response.statusCode != 200 {
                let detail = data.flatMap { String(data: $0.prefix(400), encoding: .utf8) } ?? ""
                failure = NSError(domain: "fixture", code: response.statusCode,
                                  userInfo: [NSLocalizedDescriptionKey: path + " · " + detail])
            }
            done.fulfill()
        }.resume()
        wait(for: [done], timeout: 10)
        if let failure { throw failure }
    }
    private func waitForCount(_ key: String, minimum: Int, maximum: Int = .max) throws {
        let deadline = Date().addingTimeInterval(15)
        while Date() < deadline {
            let count = try fixtureCount(key)
            if count >= minimum && count <= maximum {
                let record = XCTAttachment(string: "\(key)=\(count), required>=\(minimum)")
                record.name = "数据库结果-" + key
                record.lifetime = .keepAlways
                add(record)
                return
            }
            Thread.sleep(forTimeInterval:0.25)
        }
        XCTFail("Missing persisted result \(key)")
    }

    private func fixtureCount(_ key: String) throws -> Int {
        let done = expectation(description: key)
        var count: Int?
        URLSession.shared.dataTask(with: URL(string: controlURL + "/status")!) { data, _, _ in
            if let data, let counts = try? JSONSerialization.jsonObject(with: data) as? [String:Int] { count = counts[key] }
            done.fulfill()
        }.resume()
        wait(for: [done], timeout: 5)
        return try XCTUnwrap(count)
    }
}
