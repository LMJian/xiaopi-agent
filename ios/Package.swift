// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "PersonalAgentIdentity",
    platforms: [.iOS(.v17), .macOS(.v14)],
    products: [.library(name: "Identity", targets: ["Identity"])],
    targets: [
        .target(name: "Identity"),
        .testTarget(name: "IdentityTests", dependencies: ["Identity"])
    ]
)
