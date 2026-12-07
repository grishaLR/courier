import SwiftUI

struct MainTabView: View {
    @EnvironmentObject var authManager: AuthManager
    @AppStorage(BlueskyNoticeView.shownKey) private var blueskyNoticeShown = false
    @State private var showBlueskyNotice = false

    var body: some View {
        TabView {
            InboxView()
                .tabItem {
                    Label("Inbox", systemImage: "bell.fill")
                }

            PreferencesView()
                .tabItem {
                    Label("Preferences", systemImage: "slider.horizontal.3")
                }
        }
        // Switching accounts rebuilds the tabs: the inbox, preferences and
        // live stream load for the newly active account.
        .id(authManager.did)
        .tint(Color.accentColor)
        .onAppear {
            if !blueskyNoticeShown { showBlueskyNotice = true }
        }
        .sheet(isPresented: $showBlueskyNotice, onDismiss: { blueskyNoticeShown = true }) {
            BlueskyNoticeView()
        }
    }
}
