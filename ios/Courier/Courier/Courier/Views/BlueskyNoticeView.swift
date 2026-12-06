import SwiftUI

/// Shown once, after the first sign-in: Bluesky's own app already sends
/// notifications, so each Bluesky notification could arrive twice.
struct BlueskyNoticeView: View {
    /// Bluesky's entry in Courier's per-app preferences.
    static let blueskyApp = "app.bsky"
    static let shownKey = "blueskyNoticeShown"

    @Environment(\.dismiss) private var dismiss
    @State private var isSaving = false
    @State private var errorMessage: String?

    var body: some View {
        VStack(spacing: 20) {
            Image(systemName: "bell.badge")
                .font(.system(size: 44))
                .foregroundStyle(Color.accentColor)
                .padding(.top, 32)

            Text("Already using the Bluesky app?")
                .font(.title2.bold())
                .multilineTextAlignment(.center)

            Text("Bluesky sends its own notifications for likes, replies and follows, so you may get each one twice.")
                .multilineTextAlignment(.center)
                .foregroundStyle(.secondary)

            Spacer(minLength: 0)

            if let errorMessage {
                Text(errorMessage)
                    .font(.caption)
                    .foregroundStyle(.red)
                    .multilineTextAlignment(.center)
            }

            Button {
                Task { await turnOffBluesky() }
            } label: {
                if isSaving {
                    ProgressView().frame(maxWidth: .infinity)
                } else {
                    Text("Turn off Bluesky in Courier").frame(maxWidth: .infinity)
                }
            }
            .buttonStyle(.borderedProminent)
            .controlSize(.large)
            .disabled(isSaving)

            Button {
                dismiss()
            } label: {
                Text("Keep both").frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)
            .controlSize(.large)
            .disabled(isSaving)

            Text("To keep both, you can turn off notifications in the Bluesky app's settings instead. You can change this later in Preferences.")
                .font(.footnote)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .padding(.bottom, 8)
        }
        .padding(.horizontal, 24)
        .background(Color("BackgroundColor").ignoresSafeArea())
        .presentationDetents([.medium, .large])
    }

    private func turnOffBluesky() async {
        isSaving = true
        errorMessage = nil
        do {
            try await APIClient.shared.setAppEnabled(Self.blueskyApp, enabled: false)
            dismiss()
        } catch {
            errorMessage = "Couldn't turn off Bluesky. Try again, or later in Preferences."
        }
        isSaving = false
    }
}
