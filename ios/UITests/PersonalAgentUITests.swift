import XCTest
import UIKit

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
        let ready = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in login.exists || home.exists }, object: nil)
        XCTAssertEqual(XCTWaiter.wait(for: [ready], timeout: 15), .completed)
        if login.exists {
            replace(login, with: address)
            tap("login.apple")
        }
        XCTAssertTrue(home.waitForExistence(timeout: 15))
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
        XCTAssertTrue(app.staticTexts["已连接 Apple 账号"].waitForExistence(timeout: 10))
        try waitForCount("active_apple_identities", minimum: 1, maximum: 1)
    }

    func testFirstMessageValidationKeepsDraft() throws {
        let conversationCount = try fixtureCount("conversations")
        app.terminate()
        app.launchArguments.append("--ui-test-oversized-first-draft")
        app.launch()
        let input = field("chat.input")
        let invalid = String(repeating: "a", count: 8193)
        XCTAssertTrue(input.waitForExistence(timeout: 8))
        XCTAssertEqual(input.value as? String, invalid)
        tap("chat.send")
        XCTAssertTrue(app.staticTexts["消息最多可包含 8192 个字符。"].waitForExistence(timeout: 5))
        XCTAssertEqual(input.value as? String, invalid)
        XCTAssertEqual(try fixtureCount("conversations"), conversationCount)
        let corrected = "帮我安排一个轻松的散步计划"
        tap(corrected)
        XCTAssertEqual(input.value as? String, corrected)
        tap("chat.send")
        XCTAssertTrue(app.staticTexts[corrected].waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        XCTAssertEqual(try fixtureCount("conversations"), conversationCount + 1)
    }

    func testLargestTextCanStartConversation() throws {
        let example = "帮我安排一个轻松的散步计划"
        let normalHeight = app.buttons[example].frame.height
        app.terminate()
        app.launchArguments += ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"]
        app.launch()
        let button = app.buttons[example]
        XCTAssertTrue(button.waitForExistence(timeout: 12))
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
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
    }

    func testInitialListFailuresOfferRetry() throws {
        let emptyTitles = ["还没有对话", "有合适的建议时，我会告诉你", "创建后可查看四个周期，以及无更新、跳过或失败的原因。"]
        func checkFailedRead(_ emptyTitle: String) throws {
            let retry = app.buttons["重试"]
            XCTAssertTrue(retry.waitForExistence(timeout: 8))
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
        XCTAssertTrue(active.waitForExistence(timeout: 8))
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
        XCTAssertTrue(retry.waitForExistence(timeout: 8))
        XCTAssertFalse(more.exists)
        try control("/network", body: ["state": "online"])
        retry.tap()
        XCTAssertTrue(olderActive.waitForExistence(timeout: 8))

        let pausedFilter = app.buttons["已暂停"]
        for _ in 0..<14 {
            if pausedFilter.exists && pausedFilter.isHittable { break }
            app.swipeDown()
        }
        tap("已暂停")
        XCTAssertTrue(paused.waitForExistence(timeout: 8))
        XCTAssertFalse(active.exists)
        XCTAssertFalse(app.staticTexts["没有已暂停的任务"].exists)
        capture("已暂停分类首屏")
    }

    @MainActor
    func testConversationVoiceOverAnnouncesSpeakers() throws {
        guard #available(iOS 27.0, *) else { throw XCTSkip("System VoiceOver testing requires iOS 27") }
        let question = "Please make a simple walking plan."
        send(question)
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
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
        XCTAssertTrue(app.staticTexts["已生效"].waitForExistence(timeout: 8))
        try checkMemoryAppearance(dark: false)
        app.terminate()
        app.launchArguments.append("--ui-test-dark")
        app.launch()
        XCTAssertTrue(app.tabBars.buttons["我的"].waitForExistence(timeout: 12))
        tab("我的")
        tap("小皮记住的事")
        XCTAssertTrue(app.staticTexts["已生效"].waitForExistence(timeout: 8))
        try checkMemoryAppearance(dark: true)
        for name in ["编辑", "查看来源", "删除"] {
            let button = app.buttons[name].firstMatch
            XCTAssertGreaterThanOrEqual(button.frame.height, 44, name)
            XCTAssertGreaterThanOrEqual(button.frame.width, 44, name)
        }
        switchOn("选入导出")
        let selected = app.buttons["导出已选（1条）"]
        XCTAssertTrue(selected.waitForExistence(timeout: 5))
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["当前确认内容"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.buttons["login.apple"].waitForExistence(timeout: 10))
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
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 15))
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
        XCTAssertTrue(pending.waitForExistence(timeout: 8))
        let disconnect = app.buttons["login.disconnect"]
        XCTAssertTrue(disconnect.waitForExistence(timeout: 5))
        disconnect.tap()
        tap("取消")
        XCTAssertTrue(pending.exists)
        XCTAssertFalse(app.textFields["login.address"].exists)

        disconnect.tap()
        tap("清除本机登录并继续")
        let address = app.textFields["login.address"]
        XCTAssertTrue(address.waitForExistence(timeout: 8))
        XCTAssertEqual(address.value as? String, "https://43.143.59.152")
        capture("离线退出后恢复新服务登录表单")

        try control("/network", body: ["state": "online"])
        let env = ProcessInfo.processInfo.environment
        replace(address, with: try XCTUnwrap(env["UI_G02_URL"]))
        tap("login.apple")
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 15))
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
        XCTAssertTrue(more.waitForExistence(timeout: 5))
        XCTAssertTrue(more.isHittable)
        more.tap()
        let target = app.buttons["approval.00000000-0000-4000-8000-000000000001"]
        XCTAssertTrue(target.waitForExistence(timeout: 10))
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
        XCTAssertTrue(app.buttons["已查看系统日历，登记核对结果"].waitForExistence(timeout: 10))
        tap("已查看系统日历，登记核对结果")
        let note = field("calendar.resolution.note")
        XCTAssertTrue(note.waitForExistence(timeout: 5))
        replace(note, with: "Synthetic scoped reconciliation beyond the first history page.")
        tap("未写入")
        try waitForCount("calendar_unknown", minimum: 0, maximum: 0)
        try control("/approval-pagination-clear")
        try waitForCount("pending_approvals", minimum: 0, maximum: 0)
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
        let cancellation = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'chat.cancel.'")).firstMatch
        XCTAssertTrue(cancellation.waitForExistence(timeout: 8))
        let runID = String(cancellation.identifier.dropFirst("chat.cancel.".count))
        cancellation.tap()
        try waitForCount("latest_main_canceled", minimum: 1)
        let canceled = app.descendants(matching: .any)["chat.run." + runID + ".canceled"].firstMatch
        XCTAssertTrue(canceled.waitForExistence(timeout: 8))
    }

    func testCompleteExistingBusinessJourney() throws {
        capture("对话首页")
        send("Please make a simple walking plan.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        dismissKeyboard()
        capture("真实流式对话结果")
        tap("历史会话")
        XCTAssertTrue(app.staticTexts["之前聊过的事"].waitForExistence(timeout: 5))
        tap("关闭")

        send("Please remember to give three points first.")
        waitForAssistant()
        dismissKeyboard()
        tab("我的")
        tap("小皮记住的事")
        XCTAssertTrue(app.staticTexts["待你确认"].waitForExistence(timeout: 10))
        tap("查看并确认")
        let memory = app.textViews["memory.content"]
        XCTAssertTrue(memory.waitForExistence(timeout: 5))
        replace(memory, with: "Start with three points.")
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts["已生效"].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["Start with three points."].exists)
        capture("记忆确认与编辑")
        back()

        tab("任务")
        tap("创建提醒")
        let instruction = field("task.instruction")
        XCTAssertTrue(instruction.waitForExistence(timeout: 6))
        replace(instruction, with: "UI stretch reminder")
        tap("确认创建提醒")
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS 'UI stretch reminder'")).firstMatch.waitForExistence(timeout: 8))
        try control("/precise-task-limits")
        let taskID = try openFixtureTask("UI stretch reminder")
        XCTAssertTrue(app.staticTexts["任务详情"].waitForExistence(timeout: 5))
        XCTAssertTrue(app.staticTexts["允许迟到, 1 分钟"].waitForExistence(timeout: 8))
        capture("任务详情与完整条件")
        tap("编辑提醒")
        let edit = field("task.edit.instruction")
        XCTAssertTrue(edit.waitForExistence(timeout: 5))
        replace(edit, with: "UI stretch reminder updated")
        tap("保存修改")
        XCTAssertTrue(app.staticTexts["UI stretch reminder updated"].waitForExistence(timeout: 8))
        try waitForCount("precise_limits_preserved", minimum: 1)
        tap("暂停任务")
        XCTAssertTrue(app.staticTexts["已暂停"].waitForExistence(timeout: 7))
        tap("恢复任务")
        XCTAssertTrue(app.buttons["暂停任务"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.staticTexts["topic.preview.example"].waitForExistence(timeout: 6))
        XCTAssertFalse(app.staticTexts["topic.preview.reason"].exists)
        back()
        tap("确认并保存授权")
        XCTAssertTrue(app.staticTexts["已保存。"].waitForExistence(timeout: 8))
        tap("试运行已保存的规则")
        XCTAssertTrue(app.staticTexts["topic.preview.reason"].waitForExistence(timeout: 6))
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
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "结合已确认偏好")).firstMatch.waitForExistence(timeout: 10))
        capture("持久建议与反馈入口")
        tap("本次提供的偏好")
        XCTAssertTrue(app.staticTexts["Start with three points."].waitForExistence(timeout: 6))
        XCTAssertTrue(app.buttons["管理偏好"].exists)
        capture("本次建议实际提供的偏好")
        back()
        tap("反馈")
        tap("有用")

        tab("我的")
        tap("隐私与授权")
        tap("撤回这项授权")
        tap("确认撤回")
        XCTAssertTrue(app.staticTexts["当前没有启用的主动授权"].waitForExistence(timeout: 8))
        capture("授权撤回")
        tab("建议")
        tap("本次提供的偏好")
        XCTAssertTrue(app.staticTexts["memory.references.unavailable"].waitForExistence(timeout: 6))
        XCTAssertFalse(app.staticTexts["Start with three points."].exists)
        back()
        tab("我的")
        back()
        tap("小皮记住的事")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["当前确认内容"].waitForExistence(timeout: 8))
        tap("联网查看原始消息")
        XCTAssertTrue(app.staticTexts["Please remember to give three points first."].waitForExistence(timeout: 8))
        back()
        tap("关闭")
        tap("删除")
        app.sheets.buttons["删除"].tap()
        XCTAssertTrue(app.staticTexts["从你的偏好开始"].waitForExistence(timeout: 8))
        capture("记忆来源与删除")
        back()
        tap("健康与定位")
        XCTAssertTrue(app.buttons["device-rules.check"].waitForExistence(timeout: 5))
        tap("device-rules.check")
        capture("设备监听入口")
        back()
        tap("日历与通知")
        XCTAssertTrue(app.buttons["开启结果通知"].waitForExistence(timeout: 5) || app.buttons["关闭结果通知"].exists)
        back()
        tap("帮助与诊断")
        tap("端侧能力测试")
        XCTAssertTrue(app.buttons["检查今天的步数是否可见"].waitForExistence(timeout: 5))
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
        XCTAssertTrue(app.buttons["已查看系统日历，登记核对结果"].waitForExistence(timeout: 12))
        tap("已查看系统日历，登记核对结果")
        XCTAssertTrue(app.staticTexts["合成日历安排"].exists)
        let note = field("calendar.resolution.note")
        XCTAssertTrue(note.waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["已写入"].isEnabled)
        replace(note, with: "  ")
        XCTAssertFalse(app.buttons["未写入"].isEnabled)
        let explanation = "Synthetic reconciliation after a lost result."
        replace(note, with: explanation)
        defer { try? control("/network", body: ["state": "online"]) }
        try control("/network", body: ["state": "offline"])
        tap("已写入")
        let failure = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "503")).firstMatch
        XCTAssertTrue(failure.waitForExistence(timeout: 8))
        XCTAssertEqual(note.value as? String, explanation)
        try control("/network", body: ["state": "online"])
        try control("/calendar-resolution-version-bump")
        tap("已写入")
        let refreshResolution = app.buttons["刷新核对状态"]
        XCTAssertTrue(refreshResolution.waitForExistence(timeout: 8))
        XCTAssertFalse(app.buttons["已写入"].isEnabled)
        XCTAssertEqual(note.value as? String, explanation)
        tap("刷新核对状态")
        XCTAssertTrue(refreshResolution.waitForNonExistence(timeout: 8))
        XCTAssertEqual(note.value as? String, explanation)
        tap("已写入")
        try waitForCount("calendar_success", minimum: 1)
        XCTAssertTrue(app.staticTexts["已登记核对结果。"].waitForExistence(timeout: 8))
        capture("日历未知结果核对")
        tap("关闭")

        send("Reply slowly so I can cancel this run.")
        dismissKeyboard()
        try waitForCount("running_main", minimum: 1)
        tap("对话选项")
        tap("重新同步")
        let cancellation = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'chat.cancel.'")).firstMatch
        XCTAssertTrue(cancellation.waitForExistence(timeout: 8))
        let runID = String(cancellation.identifier.dropFirst("chat.cancel.".count))
        cancellation.tap()
        try waitForCount("canceled_runs", minimum: 1)
        try waitForCount("latest_main_canceled", minimum: 1)
        let canceled = app.descendants(matching: .any)["chat.run." + runID + ".canceled"].firstMatch
        XCTAssertTrue(canceled.waitForExistence(timeout: 8))
        try control("/network", body: ["state":"offline"])
        send("Please keep this queued message until reconnect.")
        dismissKeyboard()
        XCTAssertTrue(app.staticTexts["待同步"].waitForExistence(timeout: 5))
        capture("离线消息保留")
        try control("/network", body: ["state":"online"])
        tap("对话选项")
        tap("重新同步")
        expectation(for: NSPredicate(format: "exists == false"), evaluatedWith: app.staticTexts["待同步"])
        waitForExpectations(timeout: 10)
        capture("重连后消息提交")
        app.terminate(); app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 12))
        capture("Keychain 与冷启动恢复")
        tab("我的")
        tap("账号与连接")
        tap("退出登录")
        try control("/network", body:["state":"offline"])
        tap("退出登录")
        XCTAssertTrue(app.staticTexts["已停止使用本地身份，等待服务端确认退出。"].waitForExistence(timeout: 8))
        try control("/network", body:["state":"online"])
        tap("重试同步")
        XCTAssertTrue(app.buttons["login.apple"].waitForExistence(timeout: 12))
        capture("离线退出与重连撤销")
    }

    func testLongConversationCanLoadAndContinue() throws {
        try control("/long-conversation")
        tab("对话")
        tap("历史会话")
        tap("长会话回归")
        let latest = app.staticTexts["长历史最后一条"]
        XCTAssertTrue(latest.waitForExistence(timeout: 45))
        XCTAssertTrue(latest.isHittable)
        capture("长会话定位到最后一条")
        let input = "Synthetic message after a long history"
        send(input)
        dismissKeyboard()
        XCTAssertTrue(app.staticTexts[input].waitForExistence(timeout: 12))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 20))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].isHittable)
    }

    func testEarlierMessagesAndReturnToLatest() throws {
        try control("/paged-conversation")
        tap("历史会话")
        tap("分段会话回归")
        let latest = app.staticTexts["长历史最后一条"]
        XCTAssertTrue(latest.waitForExistence(timeout: 12))
        XCTAssertTrue(latest.isHittable)
        let earlier = app.buttons["显示更早的消息"]
        for _ in 0..<5 where !earlier.isHittable { app.swipeDown() }
        XCTAssertTrue(earlier.isHittable)
        earlier.tap()
        let first = app.staticTexts["分段会话回归"]
        XCTAssertTrue(first.waitForExistence(timeout: 8))
        app.swipeDown()
        XCTAssertTrue(first.isHittable)
        tap("回到最新")
        XCTAssertTrue(latest.isHittable)
    }

    func testNewConversationFromTaskDetailCanSend() throws {
        tab("任务")
        tap("创建提醒")
        let instruction = field("task.instruction")
        XCTAssertTrue(instruction.waitForExistence(timeout: 8))
        replace(instruction, with: "Review navigation reminder")
        verifyKeyboardDismissal("提醒内容输入")
        XCTAssertEqual(instruction.value as? String, "Review navigation reminder")
        tap("确认创建提醒")
        tap("Review navigation reminder")
        XCTAssertTrue(app.staticTexts["任务详情"].waitForExistence(timeout: 8))
        app.swipeUp()
        tap("打开相关对话")
        tap("对话选项")
        tap("新建对话")

        let text = "Synthetic message in the newly created conversation"
        let input = field("chat.input")
        XCTAssertTrue(input.waitForExistence(timeout: 8))
        send(text)
        dismissKeyboard()
        XCTAssertNotEqual(input.value as? String, text, "Sending must clear the active conversation's composer")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        capture("关联对话新建后发送成功")

        app.terminate(); app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 12))
        tap("历史会话")
        tap(text)
        XCTAssertTrue(app.staticTexts[text].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.staticTexts["待同步"].waitForExistence(timeout: 8))
        app.terminate()
        try control("/task-version-bump")
        try control("/network", body: ["state":"online"])
        app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 12))
        tap("历史会话")
        tap("「合成日历安排」 2027-01-02 20:00 to 20:15 UTC create calendar.")
        XCTAssertTrue(app.staticTexts["任务状态已变化，原请求已保留"].waitForExistence(timeout: 15))
        tap("刷新任务状态")
        tap("按当前状态重新提交")
        try waitForCount("continued_tasks", minimum: 1)
        try waitForCount("pending_approvals", minimum: 1)
        try waitForCount("extended_calendar_deadlines", minimum: 0, maximum: 0)
        tap("审批与设备")
        tap("刷新待处理事项")
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", "续办合成标题")).firstMatch.waitForExistence(timeout: 10))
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
        XCTAssertTrue(app.staticTexts["任务已建立"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        tap("历史会话")
        tap("digest.open")
        let instruction = field("digest.instruction")
        XCTAssertTrue(instruction.waitForExistence(timeout: 8))
        let draft = instruction.value as? String
        instruction.tap()
        verifyKeyboardDismissal("整理要求输入")
        XCTAssertEqual(instruction.value as? String, draft)
        let first = app.buttons["digest.source"].firstMatch
        XCTAssertTrue(first.waitForExistence(timeout: 8))
        XCTAssertTrue(first.label.contains(source))
        XCTAssertFalse(app.buttons["digest.start"].isEnabled)
        first.tap()
        capture("选择整理来源")
        tap("digest.start")
        let result = app.staticTexts["本次整理完成，已列出合成阅读计划。"]
        XCTAssertTrue(result.waitForExistence(timeout: 15))
        tab("任务")
        tab("对话")
        XCTAssertTrue(result.waitForExistence(timeout: 10))
        tap("历史会话")
        tap("整理 · 1 个来源")
        send("仅列书名")
        let followup = app.staticTexts["补充整理完成，保留三本书名。"]
        XCTAssertTrue(followup.waitForExistence(timeout: 15))
        capture("同一整理会话补问")
        tap("历史会话")
        tap(source)
        XCTAssertTrue(app.staticTexts[source].waitForExistence(timeout: 8))
        tap("对话选项")
        tap("清除对话历史")
        tap("清除历史")
        XCTAssertTrue(app.staticTexts[source].waitForNonExistence(timeout: 10))
        tap("历史会话")
        tap("整理 · 1 个来源")
        XCTAssertTrue(app.staticTexts["整理历史已清除，请从历史会话重新选择来源。"].waitForExistence(timeout: 10))
        XCTAssertFalse(result.exists)
        XCTAssertFalse(followup.exists)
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
        XCTAssertTrue(app.staticTexts["已生效"].waitForExistence(timeout: 8))
        tab("对话")
        tap("对话选项")
        tap("新建对话")
        send("Apply my confirmed source boundary preference.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        tap("message.memoryReferences")
        XCTAssertTrue(app.staticTexts["Confirmed source boundary preference."].waitForExistence(timeout: 8))
        capture("回复的偏好依据")
        back()
        tab("我的")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["当前确认内容"].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["Confirmed source boundary preference."].exists)
        tap("联网查看原始消息")
        XCTAssertTrue(app.staticTexts[original].waitForExistence(timeout: 8))
        capture("记忆当前确认内容与原始来源分开")
        back()
        tap("关闭")
        try control("/source-tombstone")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["原始来源当前不可访问。"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(calendar.waitForExistence(timeout: 10))
        let previousCalendarSuccesses = try fixtureCount("calendar_success")
        calendar.tap()
        tap("写入")
        allowCalendarWriteIfPrompted()
        XCTAssertTrue(app.staticTexts["已写入并回传"].waitForExistence(timeout: 12))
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
        XCTAssertTrue(app.staticTexts["Synthetic export preview content."].waitForExistence(timeout: 8))
        tap("导出全部已确认记忆")
        switchOn("export.confirm")
        tap("export.generate")
        let preview = app.staticTexts["export.preview"]
        XCTAssertTrue(preview.waitForExistence(timeout: 10))
        XCTAssertTrue(preview.label.contains("Synthetic export preview content."))
        capture("已确认记忆同步导出纯文本预览")
        tap("export.share")
        let close = app.buttons["Close"].firstMatch
        if close.waitForExistence(timeout: 5) { close.tap() }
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
        XCTAssertTrue(app.buttons["login.apple"].waitForExistence(timeout: 10))
        try control("/export-release")
        let environment = ProcessInfo.processInfo.environment
        replace(app.textFields["login.address"], with: try XCTUnwrap(environment["UI_G02_URL"]))
        tap("login.apple")
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 12))
        capture("导出下载途中退出后丢弃迟到响应")
        tab("任务")
        tap("长期目标")
        tap("创建四周回顾")
        switchOn("goal.authorize")
        tap("确认创建四周回顾")
        tap("连续四周做周回顾")
        XCTAssertTrue(app.staticTexts["已结束 0/4 期 · 已发布 0 份总结"].waitForExistence(timeout: 8))
        capture("四周目标授权与固定周期")
        tap("暂停目标")
        tap("确认更改")
        XCTAssertTrue(app.buttons["恢复目标"].waitForExistence(timeout: 8))
        tap("恢复目标")
        tap("确认更改")
        XCTAssertTrue(app.buttons["暂停目标"].waitForExistence(timeout: 8))
        try control("/goal-due")
        back()
        tap("连续四周做周回顾")
        let reason = app.staticTexts["本期没有符合范围的新结果。"]
        for _ in 0..<4 { if reason.exists { break }; app.swipeDown() }
        XCTAssertTrue(reason.waitForExistence(timeout: 12))
        capture("四周目标无更新与独立周期进度")
        try control("/goal-due", body: ["facts":"include"])
        back()
        tap("连续四周做周回顾")
        tap("查看本期总结")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "第 2 周回顾")).firstMatch.waitForExistence(timeout: 10))
        capture("四周目标复核已验证任务后发布原生消息")
        back()
        app.swipeUp()
        for name in ["暂停目标", "取消并撤销授权"] {
            let button = app.buttons[name]
            XCTAssertTrue(button.waitForExistence(timeout: 8), name)
            XCTAssertGreaterThanOrEqual(button.frame.height, 44, name)
            XCTAssertGreaterThanOrEqual(button.frame.width, 44, name)
        }
        tap("取消并撤销授权")
        tap("确认撤销授权")
        for _ in 0..<4 { app.swipeDown() }
        XCTAssertTrue(app.staticTexts["已结束 4/4 期 · 已发布 1 份总结"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.staticTexts["已暂停"].waitForExistence(timeout: 8))
        tap("编辑提醒")
        replace(field("task.edit.instruction"), with: "UI retry reminder edited")
        tap("保存修改")
        XCTAssertTrue(app.staticTexts["UI retry reminder edited"].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["已暂停"].exists)
        capture("暂停中编辑保留暂停状态")
        tap("恢复任务")
        XCTAssertTrue(app.buttons["暂停任务"].waitForExistence(timeout: 8))
        tap("task.checkDeviceRule")
        try control("/fail-next-reminder", body: ["task_id": taskID])
        try control("/matched-event", body: ["task_id": taskID])
        try waitForCount("failed_reminders", minimum: 1)
        try waitForCount("independent_event_completed", minimum: 1)
        back()
        let attention = app.staticTexts["需要你处理"]
        XCTAssertTrue(attention.waitForExistence(timeout: 8))
        let retryRows = app.buttons.matching(identifier: "tasks.row." + taskID.lowercased())
        XCTAssertTrue(retryRows.firstMatch.waitForExistence(timeout: 8))
        XCTAssertEqual(retryRows.count, 1, "A retryable task must appear only once")
        tap("UI retry reminder edited")
        let retryCheck = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '可在下方重新执行'")).firstMatch
        XCTAssertTrue(retryCheck.waitForExistence(timeout: 8))
        tap("重新执行失败的提醒")
        tap("重新执行")
        try waitForCount("retried_reminders", minimum: 1)
        back()
        tap("已结束")
        tap("UI independent shared-rule reminder")
        let independentTrigger = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.deviceTrigger' AND label == %@", "提醒消息已发布")).firstMatch
        XCTAssertTrue(independentTrigger.waitForExistence(timeout: 8))
        back()
        tap("UI retry reminder edited")
        let trigger = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.deviceTrigger' AND label == %@",
            "提醒消息已发布")).firstMatch
        XCTAssertTrue(trigger.waitForExistence(timeout: 8))
        capture("真实计算故障后原事件显示重算成功并发布")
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
        XCTAssertTrue(status.waitForExistence(timeout: 12))
        XCTAssertFalse(app.buttons["写入日历"].exists)
        capture("跨午夜日程在原对话补充、编辑及写入")
    }

    func testConversationReminderCanBeEditedAndConfirmed() throws {
        send("请创建聊天提醒")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tab("任务")
        XCTAssertTrue(app.staticTexts["需要你处理"].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["合成聊天提醒"].exists)
        tab("对话")
        let pending = try fixtureCount("pending_approvals")
        tap("1 分钟后提醒我")
        let system = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let prompt = system.alerts.containing(NSPredicate(format: "label CONTAINS[c] 'Notifications' OR label CONTAINS '通知'")).firstMatch
        if prompt.waitForExistence(timeout: 3) {
            let allow = prompt.buttons.matching(NSPredicate(format: "label == 'Allow' OR label == '允许'")).firstMatch
            XCTAssertTrue(allow.isHittable)
            allow.tap()
        }
        let notice = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'approval.followupStatus' AND label CONTAINS '已设置'")).firstMatch
        XCTAssertTrue(notice.waitForExistence(timeout: 8))
        tap("1 分钟后提醒我")
        XCTAssertTrue(notice.waitForExistence(timeout: 8))
        XCTAssertEqual(try fixtureCount("pending_approvals"), pending)
        // Cold launch reuses a real queued request to exercise the same routing as a notification tap.
        // It does not wait for delivery or claim a physical lock-screen interaction.
        app.terminate()
        app.launchArguments.append("--ui-open-pending-approval")
        app.launch()
        XCTAssertTrue(app.navigationBars["待确认事项"].waitForExistence(timeout: 12))
        XCTAssertTrue(app.buttons["确认或编辑提醒"].waitForExistence(timeout: 8))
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
        XCTAssertTrue(saved.waitForExistence(timeout: 12))
        tab("任务")
        XCTAssertTrue(app.staticTexts["用户编辑后的聊天提醒"].waitForExistence(timeout: 12))
        capture("待处理事项与对话中编辑后的提醒")
    }

    func testReplyRetryKeepsOriginalUserMessage() throws {
        try control("/reply-mode", body: ["state": "interrupted"])
        defer { try? control("/reply-mode", body: ["state": "normal"]) }
        let message = "恢复回复的合成请求"
        let replies = try fixtureCount("assistant_messages")
        send(message)
        let retry = app.buttons["chat.recover.retry_reply"]
        XCTAssertTrue(retry.waitForExistence(timeout: 20))
        XCTAssertEqual(app.staticTexts.matching(identifier: message).count, 1)
        capture("回复失败显示在原消息下")
        try control("/reply-mode", body: ["state": "normal"])
        retry.tap()
        try waitForCount("assistant_messages", minimum: replies + 1, maximum: replies + 1)
        XCTAssertTrue(retry.waitForNonExistence(timeout: 12))
        XCTAssertEqual(app.staticTexts.matching(identifier: message).count, 1)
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
        XCTAssertTrue(app.staticTexts["等待提醒时间"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["task.nextReminder"].exists)
        tap("暂停任务")
        XCTAssertTrue(app.staticTexts["已暂停"].waitForExistence(timeout: 10))
        tap("恢复任务")
        XCTAssertTrue(app.staticTexts["等待提醒时间"].waitForExistence(timeout: 10))
        back()

        tap("长期目标")
        tap("创建四周回顾")
        switchOn("goal.authorize")
        switchOn("goal.trackProgress")
        replace(app.textFields["goal.progressTitle"], with: "Synthetic activity goal")
        dismissKeyboard()
        tap("确认创建四周回顾")
        try control("/goal-current-week")
        tap("连续四周做周回顾")
        XCTAssertTrue(app.staticTexts["Synthetic activity goal"].waitForExistence(timeout: 10))
        let beforeDraft = try fixtureCount("timed_reminders")
        tap("为下一步设置提醒")
        XCTAssertTrue(app.descendants(matching: .any)["task.schedule.first"].firstMatch.waitForExistence(timeout: 6))
        XCTAssertEqual(field("task.instruction").value as? String, "继续推进「Synthetic activity goal」")
        XCTAssertTrue(app.buttons["task.create"].isEnabled)
        capture("目标提醒草稿等待确认")
        tap("关闭")
        XCTAssertTrue(app.buttons["goal.linkTasks"].waitForExistence(timeout: 6))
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
        XCTAssertTrue(app.staticTexts["本周 2 / 3 次"].waitForExistence(timeout: 12))
        XCTAssertTrue(app.staticTexts["手动记录 1 次 · 提醒发布 1 次 · 日历写入 0 次"].exists)
        XCTAssertTrue(app.staticTexts["提醒发布会计入进展，不代表你已完成目标。"].exists)
        tap("进展来源")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "手动记录")).firstMatch.waitForExistence(timeout: 8))
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "提醒已发布")).firstMatch.exists)
        capture("定时提醒及两类目标进展来源")
        tap("取消并撤销授权")
        tap("确认撤销授权")
        back()
        back()

        tap(title)
        let next = app.descendants(matching: .any)["task.nextReminder"].firstMatch
        XCTAssertTrue(next.waitForExistence(timeout: 8))
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "查看原始结果")).firstMatch.waitForExistence(timeout: 8))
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
            XCTAssertTrue(app.staticTexts["提醒消息已发布"].waitForExistence(timeout: 12))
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
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "无法读取日历")).firstMatch.waitForExistence(timeout: 8))
        tap("关闭")
        open("busy")
        let slot = app.buttons["availability.slot"].firstMatch
        XCTAssertTrue(slot.waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.buttons["确认日程"].waitForExistence(timeout: 12))
        XCTAssertEqual(try fixtureCount("ready_calendar"), 0)
        tap("确认日程")
        tap("写入日历")
        allowCalendarWriteIfPrompted()
        try waitForCount("calendar_success", minimum: written + 1, maximum: written + 1)
        XCTAssertTrue(app.staticTexts["已写入日历"].waitForExistence(timeout: 12))
        capture("空档选择后经确认写入并回传")
    }

    func testDeviceRuleInspectionAndStableEventRetry() throws {
        func launchWithSteps(_ value: String) {
            app.terminate()
            app.launchEnvironment["PERSONAL_AGENT_UI_HEALTH"] = value
            app.launch()
            XCTAssertTrue(app.tabBars.buttons["任务"].waitForExistence(timeout: 12))
            tab("任务")
        }
        let title = "合成步数规则检查与恢复"
        launchWithSteps("empty")
        tap("创建提醒")
        let instruction = field("task.instruction")
        replace(instruction, with: title)
        dismissKeyboard()
        let home = app.switches["进入家附近"]
        XCTAssertTrue(home.waitForExistence(timeout: 8))
        home.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
        XCTAssertEqual(home.value as? String, "1")
        for _ in 0..<3 where !app.buttons["将当前位置设为家"].exists { app.swipeUp() }
        XCTAssertTrue(app.buttons["将当前位置设为家"].waitForExistence(timeout: 8))
        XCTAssertFalse(app.buttons["task.create"].isEnabled)
        for _ in 0..<3 where !home.isHittable { app.swipeDown() }
        home.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
        XCTAssertEqual(home.value as? String, "0")
        XCTAssertEqual(instruction.value as? String, title)
        tap("确认创建提醒")
        tap(title)
        tap("task.checkDeviceRule")
        tap("设备诊断")
        XCTAssertTrue(app.staticTexts["暂无可读步数"].waitForExistence(timeout: 12))
        let unavailable = app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '可能没有样本或未授权'")).firstMatch
        XCTAssertTrue(unavailable.waitForExistence(timeout: 8))
        capture("没有可读样本时单独展示健康状态")

        launchWithSteps("1000")
        let row = app.buttons.matching(NSPredicate(format: "label CONTAINS %@ AND label CONTAINS %@", title, "今天")).firstMatch
        XCTAssertTrue(row.waitForExistence(timeout: 12))
        tap(title)
        tap("task.checkDeviceRule")
        tap("设备诊断")
        XCTAssertTrue(app.staticTexts["尚未达到目标"].waitForExistence(timeout: 12))

        try control("/device-event-retry", body: ["state": "enabled"])
        defer { try? control("/device-event-retry", body: ["state": "disabled"]) }
        launchWithSteps("9000")
        try waitForCount("device_receipt_rebased", minimum: 1, maximum: 1)
        try waitForCount("device_event_attempts", minimum: 2, maximum: 2)
        try waitForCount("device_event_same_id", minimum: 1, maximum: 1)
        tap("已结束")
        tap(title)
        let published = app.staticTexts.matching(NSPredicate(format: "identifier == 'task.deviceTrigger' AND label CONTAINS %@", "提醒消息已发布")).firstMatch
        XCTAssertTrue(published.waitForExistence(timeout: 12))
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(
            format: "identifier == 'task.checkExplanation' AND label CONTAINS '尚未确认设备展示'")).firstMatch.exists)
        let previouslyDisplayed = try fixtureCount("displayed_event_messages")
        tap("查看原始结果")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "提醒条件已满足")).firstMatch.waitForExistence(timeout: 12))
        try waitForCount("displayed_event_messages", minimum: previouslyDisplayed + 1)
        back()
        let displayed = app.staticTexts.matching(NSPredicate(format: "identifier == 'task.deviceTrigger' AND label CONTAINS %@", "提醒已在设备展示")).firstMatch
        XCTAssertTrue(displayed.waitForExistence(timeout: 12))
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
            XCTAssertTrue(command.waitForExistence(timeout: 8))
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
        XCTAssertTrue(uploadError.waitForExistence(timeout: 8))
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
        XCTAssertTrue(app.buttons["login.apple"].waitForExistence(timeout: 12))
        try waitForCount("active_users", minimum: 0, maximum: 0)
        try waitForCount("assistant_messages", minimum: 0, maximum: 0)
        capture("合成账号删除完成")
    }

    private func tapApproval() {
        let item = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'approval.'")).firstMatch
        XCTAssertTrue(item.waitForExistence(timeout: 8))
        item.tap()
    }

    private func allowCalendarWriteIfPrompted() {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let title = NSPredicate(format: "label CONTAINS[c] 'Calendar' OR label CONTAINS '日历'")
        let alert = springboard.alerts.containing(title).firstMatch
        guard alert.waitForExistence(timeout: 5) else { return }
        let positive = NSPredicate(format: "label == 'Allow' OR label == 'Add Events Only' OR label == '允许' OR label == '仅添加日程'")
        let allow = alert.buttons.matching(positive).firstMatch
        // Verify the system prompt actually closed rather than just that a tap was dispatched.
        for _ in 0..<2 {
            XCTAssertTrue(allow.exists && allow.isHittable && allow.isEnabled)
            allow.tap()
            if alert.waitForNonExistence(timeout: 3) { return }
        }
        XCTFail("Calendar permission alert did not dismiss")
    }
    private func switchOn(_ label: String) {
        let control = app.switches[label]
        XCTAssertTrue(control.waitForExistence(timeout: 8))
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
        XCTAssertTrue(input.waitForExistence(timeout: 6))
        replace(input, with: text)
        dismissKeyboard()
        let button = app.buttons["chat.send"]
        let ready = NSPredicate { _, _ in button.exists && button.isEnabled && button.isHittable }
        let visible = XCTNSPredicateExpectation(predicate: ready, object: nil)
        guard XCTWaiter.wait(for: [visible], timeout: 8) == .completed else {
            XCTFail("Send button did not become enabled and hittable")
            return
        }
        button.tap()
    }
    private func verifyKeyboardDismissal(_ screenshot: String) {
        let done = app.buttons["完成"].firstMatch
        XCTAssertTrue(done.waitForExistence(timeout: 5))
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
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format:"label CONTAINS %@", "已收到操作结果")).firstMatch.waitForExistence(timeout:15))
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
        XCTAssertTrue(row.waitForExistence(timeout: 8), "Missing task \(title)")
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
            XCTAssertTrue(element.exists || element.waitForExistence(timeout: 8), "Missing button \(label)")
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
        XCTAssertTrue(item.exists || item.waitForExistence(timeout: 5))
        item.tap()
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
