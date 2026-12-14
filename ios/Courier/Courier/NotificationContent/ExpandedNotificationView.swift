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

    /// The most lines a post shows: past that, iOS has no room above the
    /// long-press menu anyway.
    static let mainLines = 14

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            // Who and where, as the banner had them: iOS hides the banner's
            // own avatar while this view shows.
            HStack(alignment: .center, spacing: 12) {
                SenderAvatar(avatar: model.avatar, badge: model.badge)
                VStack(alignment: .leading, spacing: 3) {
                    if !model.headline.isEmpty {
                        Text(model.headline)
                            .font(.subheadline.weight(.semibold))
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    let source = model.source.isEmpty ? model.title : model.source
                    if !source.isEmpty {
                        Text(source)
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                    }
                }
            }
            Divider()
            VStack(alignment: .leading, spacing: 12) {
                if let details = model.details, details.hasContent {
                    content(details)
                } else {
                    if !model.preview.isEmpty {
                        Text(model.preview)
                            .font(.subheadline)
                            .lineLimit(ExpandedNotificationView.mainLines)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    // The picture needs no details: it came with the push.
                    if let picture = model.picture {
                        StickerImage(url: picture)
                    }
                    if model.loading {
                        ProgressView().controlSize(.small)
                    }
                }
            }
        }
        .padding(.horizontal, 20)
        .padding(.vertical, 18)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    @ViewBuilder private func content(_ d: NotificationDetails) -> some View {
        if let p = d.profile {
            // The header already shows their avatar.
            ProfileCardView(card: p, showAvatar: model.avatar == nil)
        }
        if let theirs = d.theirs {
            SideView(side: theirs, quoted: false, picture: model.picture)
        }
        if let subject = d.subject {
            // Under their words, what they answered: yours, set back.
            SideView(side: subject, quoted: d.theirs != nil, picture: model.picture)
        }
    }
}

/// The sender's avatar with the app's icon badged on it, as in the banner.
struct SenderAvatar: View {
    let avatar: URL?
    let badge: URL?
    private let side: CGFloat = 44

    var body: some View {
        ZStack(alignment: .bottomTrailing) {
            Group {
                if let avatar {
                    AnimatedImage(url: avatar, size: side, fill: true)
                } else if let badge {
                    AnimatedImage(url: badge, size: side, fill: true)
                } else {
                    Image(systemName: "person.fill")
                        .foregroundStyle(.secondary)
                }
            }
            .frame(width: side, height: side)
            .background(.secondary.opacity(0.15))
            .clipShape(Circle())

            if avatar != nil, let badge {
                AnimatedImage(url: badge, size: 18, fill: true)
                    .frame(width: 18, height: 18)
                    .clipShape(RoundedRectangle(cornerRadius: 4))
                    .padding(2)
                    .background(Color(.systemBackground), in: RoundedRectangle(cornerRadius: 6))
                    .offset(x: 4, y: 4)
            }
        }
        .accessibilityHidden(true)
    }
}

struct SideView: View {
    let side: DetailSide
    let quoted: Bool
    /// The notification's own picture (a status's bufo): a sticker, playing.
    var picture: URL? = nil

    var body: some View {
        let inner = VStack(alignment: .leading, spacing: 8) {
            if let text = side.text, !text.isEmpty {
                Text(text)
                    .font(quoted ? .footnote : .subheadline)
                    .foregroundStyle(quoted ? .secondary : .primary)
                    // A long post ends in "…" rather than running past what
                    // iOS shows; what it answered needs only a few lines.
                    .lineLimit(quoted ? 4 : ExpandedNotificationView.mainLines)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if let first = side.items.first {
                if side.sensitive == true {
                    Label("Media labelled adult or graphic", systemImage: "eye.slash")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                } else if let picture, first.thumb == picture.absoluteString {
                    StickerImage(url: picture)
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
        // The box takes its shape from the post; the image fills it, cut
        // to it. An image of another shape (or one with no ratio given)
        // can't widen the view past the screen.
        Color.clear
        .aspectRatio(max(ratio, 0.75), contentMode: .fit)
        .overlay {
            AsyncImage(url: URL(string: item.thumb ?? item.full ?? "")) { phase in
                switch phase {
                case .success(let image):
                    image.resizable().aspectRatio(contentMode: .fill)
                default:
                    Rectangle().fill(.secondary.opacity(0.15))
                }
            }
        }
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
        .frame(maxWidth: .infinity, maxHeight: 360, alignment: .leading) // in line with the text
        .accessibilityLabel(item.isVideo ? "Video" : (item.alt?.isEmpty == false ? item.alt! : "Image"))
    }
}

struct ProfileCardView: View {
    let card: ProfileCard
    var showAvatar = true

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            if showAvatar { avatar }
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
