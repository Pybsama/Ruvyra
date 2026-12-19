// Ruvyra signaling for Kotlin (Android and JVM): wire types, the /rtc
// WebSocket client (OkHttp) and the data packet codec. Media goes through
// Google's WebRTC library, wired up by the app (see README.md).
plugins {
    kotlin("jvm") version "2.2.20"
    kotlin("plugin.serialization") version "2.2.20"
    `java-library`
}

group = "io.ruvyra"
version = "0.1.0"

repositories { mavenCentral() }

dependencies {
    api("com.squareup.okhttp3:okhttp:4.12.0")
    api("org.jetbrains.kotlinx:kotlinx-coroutines-core:1.10.2")
    implementation("org.jetbrains.kotlinx:kotlinx-serialization-json:1.9.0")

    testImplementation(kotlin("test"))
    testImplementation("org.junit.jupiter:junit-jupiter:5.13.4")
    testRuntimeOnly("org.junit.platform:junit-platform-launcher")
    testImplementation("com.squareup.okhttp3:mockwebserver:4.12.0")
    testImplementation("org.jetbrains.kotlinx:kotlinx-coroutines-test:1.10.2")
}

kotlin { jvmToolchain(21) }

tasks.test {
    useJUnitPlatform()
    // Shared wire fixtures (docs/Architecture.md §5), the same files the Go, JS and Swift tests use.
    systemProperty("ruvyra.fixtures", file("../../pkg/protocol/testdata").absolutePath)
    // Live test against a running server (skipped when unset).
    environment("RUVYRA_URL", System.getenv("RUVYRA_URL") ?: "")
    environment("RUVYRA_TOKEN", System.getenv("RUVYRA_TOKEN") ?: "")
    testLogging { events("passed", "skipped", "failed"); showStandardStreams = false; exceptionFormat = org.gradle.api.tasks.testing.logging.TestExceptionFormat.FULL }
}
