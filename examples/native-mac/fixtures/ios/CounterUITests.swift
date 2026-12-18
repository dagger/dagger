import XCTest

final class CounterUITests: XCTestCase {
    private var app: XCUIApplication!

    override func setUp() {
        super.setUp()
        continueAfterFailure = false
        app = XCUIApplication()
        app.launch()
    }

    override func tearDown() {
        let image = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
        image.name = "Counter"
        image.lifetime = .keepAlways
        add(image)
        super.tearDown()
    }

    func testInitialCount() {
        XCTAssertEqual(app.staticTexts["count"].label, "Count: 0")
    }

    func testAdd() {
        app.buttons["Add one"].tap()
        XCTAssertEqual(app.staticTexts["count"].label, "Count: 1")
    }

    func testReset() {
        app.buttons["Add one"].tap()
        app.buttons["Reset"].tap()
        XCTAssertEqual(app.staticTexts["count"].label, "Count: 0")
    }

    func testResetDisabledAtZero() {
        XCTAssertFalse(app.buttons["Reset"].isEnabled)
    }
}
