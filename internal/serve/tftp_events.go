package serve

import (
	"net/netip"

	"irix.fans/instigator/internal/capture"
	"irix.fans/instigator/internal/status"
	"irix.fans/instigator/internal/tftp"
	"irix.fans/instigator/internal/vfs"
)

// tftpEvents sends each transfer to the --json stream and, once it ends, to
// the capture. Clients are named by configured alias, or by IP without one.
func tftpEvents(tree *vfs.Tree, rec *capture.Recorder, st *status.Writer, aliasByIP map[netip.Addr]string) func(tftp.Event) {
	if rec == nil && st == nil {
		return nil
	}
	return func(e tftp.Event) {
		client := aliasByIP[e.Client.Addr()]
		if client == "" {
			client = e.Client.Addr().WithZone("").String()
		}
		st.TFTP(client, e.Name, string(e.Phase), e.Size, e.BytesSent, string(e.Result))
		if rec == nil || e.Phase != tftp.PhaseEnd {
			return
		}
		image, imagePath := backingImage(tree, e.Path)
		rec.TFTPTransferEnd(capture.TransferRecord{
			Client:      client,
			Name:        e.Name,
			TreePath:    e.Path,
			Image:       image,
			ImagePath:   imagePath,
			Size:        e.Size,
			BlockSize:   e.BlockSize,
			Blocks:      e.Blocks,
			BytesSent:   e.BytesSent,
			BytesAcked:  e.BytesAcked,
			Retransmits: e.Retransmits,
			DurationMS:  e.Elapsed.Milliseconds(),
			Result:      string(e.Result),
		})
	}
}

// backingImage names the media file behind a tree path and the path inside
// it, or returns empty strings for a path no media backs.
func backingImage(tree *vfs.Tree, path string) (image, imagePath string) {
	origin, err := tree.Resolve(fsName(path))
	if err != nil {
		return "", ""
	}
	switch origin.Kind {
	case vfs.OriginImage, vfs.OriginDirectory:
		return origin.Source, origin.Path
	}
	return "", ""
}
