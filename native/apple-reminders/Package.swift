// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "KataAppleReminders",
    platforms: [
        .macOS(.v14),
    ],
    products: [
        .executable(name: "kata-reminders", targets: ["KataReminders"]),
        .library(name: "KataRemindersCore", targets: ["KataRemindersCore"]),
    ],
    targets: [
        .target(name: "KataRemindersCore"),
        .executableTarget(
            name: "KataReminders",
            dependencies: ["KataRemindersCore"],
            linkerSettings: [
                .linkedFramework("EventKit"),
            ]
        ),
        .testTarget(
            name: "KataRemindersTests",
            dependencies: ["KataRemindersCore"]
        ),
    ]
)
