// swift-tools-version:5.10
// Ruvyra signaling for Swift (iOS, macOS, Linux): wire types, the /rtc
// WebSocket client and the data packet codec. Media goes through Google's
// WebRTC framework, wired up by the app (see README.md).
import PackageDescription

let package = Package(
    name: "RuvyraSignaling",
    platforms: [.iOS(.v15), .macOS(.v12)],
    products: [
        .library(name: "RuvyraSignaling", targets: ["RuvyraSignaling"]),
    ],
    targets: [
        .target(name: "RuvyraSignaling"),
        .testTarget(name: "RuvyraSignalingTests", dependencies: ["RuvyraSignaling"]),
    ]
)
