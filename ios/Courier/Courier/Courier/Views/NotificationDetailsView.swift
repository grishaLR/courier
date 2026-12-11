import SwiftUI

// The pieces an open inbox row adds under its own lines (see
// NotificationRow): each side's media under that side's words, and for a
// follow, who it is.

/// One side's media: the first picture large, or a cover while it's
/// labelled adult or graphic and not yet shown.
struct SideMedia: View {
    let side: DetailSide
    /// "Theirs" or "Yours" when both sides have media.
    let label: String?
    /// The notification's own picture (a status's bufo): a sticker.
    let picture: String?
    /// Opens the post in the person's app: Courier gives context, not a viewer.
    var onOpen: () -> Void = {}
    @State private var revealed = false

    var body: some View {
        if !side.items.isEmpty {
            VStack(alignment: .leading, spacing: 6) {
                if let label {
                    Text(label)
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(Color("SecondaryText"))
                }
                if side.sensitive == true && !revealed {
                    SensitiveCover(count: side.mediaCount ?? side.items.count) {
                        withAnimation(.easeInOut(duration: 0.2)) { revealed = true }
                    }
                } else {
                    MediaGrid(items: side.items, more: side.more, picture: picture, onOpen: onOpen)
                }
            }
        }
    }
}

/// A follow: who it is, in their own words.
struct ProfileDetails: View {
    let profile: ProfileCard

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(profile.name)
                .font(.footnote.weight(.semibold))
            if let handle = profile.handle, !handle.isEmpty, handle != profile.name {
                Text("@" + handle)
                    .font(.caption)
                    .foregroundStyle(Color("SecondaryText"))
            }
            if let bio = profile.description, !bio.isEmpty {
                Text(bio)
                    .font(.footnote)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
                    .padding(.top, 2)
            }
        }
    }
}

/// Stands in for media labelled adult or graphic: nothing is loaded until
/// the person taps to see it.
struct SensitiveCover: View {
    let count: Int
    let onShow: () -> Void

    var body: some View {
        Button(action: onShow) {
            VStack(spacing: 6) {
                Image(systemName: "eye.slash")
                    .font(.title3)
                Text("Sensitive content")
                    .font(.footnote.weight(.semibold))
                Text(count == 1 ? "Labelled adult or graphic. Tap to show." : "\(count) items labelled adult or graphic. Tap to show.")
                    .font(.caption2)
                    .multilineTextAlignment(.center)
            }
            .foregroundStyle(Color("SecondaryText"))
            .frame(maxWidth: .infinity, minHeight: 120)
            .padding(.horizontal, 12)
            .background(Color("SecondaryText").opacity(0.15), in: RoundedRectangle(cornerRadius: 10))
            .contentShape(RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Sensitive content. Tap to show.")
    }
}

/// The first image or video, large at its own shape, with "+N" when the
/// post has more: one picture keeps the row short.
struct MediaGrid: View {
    let items: [MediaItem]
    let more: Int
    /// The notification's own picture (a status's bufo): shown as a
    /// sticker, playing, rather than as a photo.
    var picture: String? = nil
    var onOpen: () -> Void

    var body: some View {
        if let item = items.first, let picture, item.thumb == picture, let url = URL(string: picture) {
            Button(action: onOpen) {
                StickerImage(url: url)
            }
            .buttonStyle(.plain)
            .accessibilityLabel(item.alt?.isEmpty == false ? item.alt! : "Image")
        } else if let item = items.first {
            tile(item, more: items.count - 1 + more)
                .aspectRatio(min(max(item.aspectRatio?.value ?? 1, 0.6), 2), contentMode: .fit)
                .frame(maxHeight: 320)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private func tile(_ item: MediaItem, more: Int) -> some View {
        Button(action: onOpen) {
            ZStack {
                // The tile takes its size from this shape alone. The photo
                // fills it as an overlay: drawn in the ZStack, a fill image
                // grew the tile to its own size, over the text around it.
                Rectangle().fill(Color("SecondaryText").opacity(0.15))
                    .overlay {
                        if let thumb = item.thumb, let url = URL(string: thumb) {
                            AsyncImage(url: url) { phase in
                                switch phase {
                                case .success(let image):
                                    image.resizable().scaledToFill()
                                case .failure:
                                    Color.clear // the tile's own background
                                default:
                                    ProgressView().controlSize(.small)
                                }
                            }
                        }
                    }
                    .clipped()
                if item.isVideo {
                    Image(systemName: "play.circle.fill")
                        .font(.largeTitle)
                        .foregroundStyle(.white.opacity(0.9))
                        .shadow(radius: 3)
                }
                if more > 0 {
                    Text("+\(more)")
                        .font(.caption.weight(.bold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 3)
                        .background(.black.opacity(0.6), in: Capsule())
                        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottomTrailing)
                        .padding(6)
                }
            }
            .clipShape(RoundedRectangle(cornerRadius: 10))
            .contentShape(RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        .accessibilityLabel(item.isVideo ? "Video" : (item.alt?.isEmpty == false ? item.alt! : "Image"))
    }
}
