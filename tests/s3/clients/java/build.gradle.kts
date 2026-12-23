plugins { application }

repositories { mavenCentral() }

dependencies {
    implementation(platform("software.amazon.awssdk:bom:2.61.6"))
    implementation("software.amazon.awssdk:s3")
    implementation("software.amazon.awssdk:s3-transfer-manager")
    implementation("com.fasterxml.jackson.core:jackson-databind:2.23.1")
    runtimeOnly("org.slf4j:slf4j-nop:2.0.20")
}

dependencyLocking { lockAllConfigurations() }

application { mainClass = "Adapter" }
