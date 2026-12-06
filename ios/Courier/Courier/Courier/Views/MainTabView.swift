import SwiftUI

struct MainTabView: View {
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
        .tint(Color.accentColor)
        .onAppear {
            if !blueskyNoticeShown { showBlueskyNotice = true }
        }
        .sheet(isPresented: $showBlueskyNotice, onDismiss: { blueskyNoticeShown = true }) {
            BlueskyNoticeView()
        }
    }
}
