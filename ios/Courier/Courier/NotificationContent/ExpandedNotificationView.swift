import SwiftUI

/// What the expanded notification shows:
/// - replies, mentions and quotes: their post in full, then yours quoted;
/// - likes and reposts: your post in full;
/// - follows: who it is (name, handle, bio);
/// - other apps: the record's text.
/// One image large, "+N more" for the rest. Media labelled adult or
/// graphic stays hidden (nothing here can be tapped to show it).
struct ExpandedNotificationView: View {
    @ObservedObject var model: ExpandedModel

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            VStack(alignment: .leading, spacing: 2) {
                if !model.title.isEmpty {
                    Text(model.title)
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(.secondary)
                }
                if !model.headline.isEmpty {
                    Text(model.headline)
                        .font(.subheadline.weight(.semibold))
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            if let details = model.details, details.hasContent {
                content(details)
            } else {
                if !model.preview.isEmpty {
                    Text(model.preview)
                        .font(.subheadline)
                        .fixedSize(horizontal: false, vertical: true)
                }
                if model.loading {
                    ProgressView().controlSize(.small)
                }
            }
        }
        .padding(16)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    @ViewBuilder private func content(_ d: NotificationDetails) -> some View {
        if let p = d.profile {
            ProfileCardView(card: p)
        }
        if let theirs = d.theirs {
            SideView(side: theirs, quoted: false)
        }
        if let subject = d.subject {
            // Under their words, what they answered: yours, set back.
            SideView(side: subject, quoted: d.theirs != nil)
        }
    }
}

struct SideView: View {
    let side: DetailSide
    let quoted: Bool

    var body: some View {
        let inner = VStack(alignment: .leading, spacing: 8) {
            if let text = side.text, !text.isEmpty {
                Text(text)
                    .font(quoted ? .footnote : .subheadline)
                    .foregroundStyle(quoted ? .secondary : .primary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if let first = side.items.first {
                if side.sensitive == true {
                    Label("Media labelled adult or graphic", systemImage: "eye.slash")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                } else {
                    LargeMedia(item: first, more: side.items.count - 1 + side.more)
                }
            }
        }
        if quoted {
            inner
                .padding(.leading, 10)
                .overlay(alignment: .leading) {
                    RoundedRectangle(cornerRadius: 1.5)
                        .fill(.secondary.opacity(0.4))
                        .frame(width: 3)
                }
        } else {
            inner
        }
    }
}

/// One image (or a video's poster) at its own shape, capped in height.
struct LargeMedia: View {
    let item: MediaItem
    let more: Int

    var body: some View {
        let ratio = item.aspectRatio?.value ?? 4.0 / 3.0
        AsyncImage(url: URL(string: item.thumb ?? item.full ?? "")) { phase in
            switch phase {
            case .success(let image):
                image.resizable().aspectRatio(contentMode: .fill)
            default:
                Rectangle().fill(.secondary.opacity(0.15))
            }
        }
        .aspectRatio(max(ratio, 0.75), contentMode: .fit)
        .frame(maxWidth: .infinity, maxHeight: 360)
        .clipShape(RoundedRectangle(cornerRadius: 10))
        .overlay {
            if item.isVideo {
                Image(systemName: "play.circle.fill")
                    .font(.largeTitle)
                    .foregroundStyle(.white.opacity(0.9))
                    .shadow(radius: 4)
            }
        }
        .overlay(alignment: .bottomTrailing) {
            if more > 0 {
                Text("+\(more) more")
                    .font(.caption.weight(.semibold))
                    .padding(.horizontal, 8)
                    .padding(.vertical, 4)
                    .background(.ultraThinMaterial, in: Capsule())
                    .padding(8)
            }
        }
        .accessibilityLabel(item.isVideo ? "Video" : (item.alt?.isEmpty == false ? item.alt! : "Image"))
    }
}

struct ProfileCardView: View {
    let card: ProfileCard

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            avatar
            VStack(alignment: .leading, spacing: 4) {
                Text(card.name)
                    .font(.headline)
                if let handle = card.handle, !handle.isEmpty, handle != card.name {
                    Text("@" + handle)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
                if let bio = card.description, !bio.isEmpty {
                    Text(bio)
                        .font(.subheadline)
                        .fixedSize(horizontal: false, vertical: true)
                        .padding(.top, 2)
                }
            }
        }
    }

    @ViewBuilder private var avatar: some View {
        let shape = Circle()
        if card.sensitive != true, let url = card.avatarURL {
            AsyncImage(url: url) { image in
                image.resizable().aspectRatio(contentMode: .fill)
            } placeholder: {
                shape.fill(.secondary.opacity(0.15))
            }
            .frame(width: 56, height: 56)
            .clipShape(shape)
        } else {
            shape.fill(.secondary.opacity(0.15))
                .frame(width: 56, height: 56)
                .overlay { Image(systemName: "person.fill").foregroundStyle(.secondary) }
        }
    }
}
