import SwiftUI

@main
struct Counter: App {
    @State private var count = 0

    var body: some Scene {
        WindowGroup {
            VStack(spacing: 24) {
                Text("Count: \(count)")
                    .font(.largeTitle.monospacedDigit())
                    .accessibilityIdentifier("count")
                Button("Add one") { count += 1 }
                    .buttonStyle(.borderedProminent)
                Button("Reset") { count = 0 }
                    .disabled(count == 0)
            }
        }
    }
}
