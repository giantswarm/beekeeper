package local

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// maxUpdates bounds the command list of a receive-pack request, which comes
// before its pack. A push of one branch needs a few hundred bytes.
const maxUpdates = 1 << 20

// refUpdate is one command of a receive-pack request: a ref and its old and
// new object IDs.
type refUpdate struct {
	old, new, ref string
	// capabilities are the client's, sent with the first command.
	capabilities []string
}

// deletes reports whether the update deletes its ref: its new ID is zero.
func (u refUpdate) deletes() bool { return strings.Trim(u.new, "0") == "" }

// readUpdates reads a receive-pack request's commands up to the flush packet
// that ends them, and returns the bytes it read with the commands. Shallow
// lines before them are skipped; a signed push is refused, as its commands
// sit inside the certificate.
func readUpdates(body io.Reader) ([]byte, []refUpdate, error) {
	var read bytes.Buffer
	var updates []refUpdate
	header := make([]byte, 4)
	for {
		if read.Len() > maxUpdates {
			return nil, nil, errors.New("the ref updates exceed 1 MiB")
		}
		if _, err := io.ReadFull(body, header); err != nil {
			return nil, nil, fmt.Errorf("incomplete ref updates: %w", err)
		}
		read.Write(header)
		n, err := strconv.ParseUint(string(header), 16, 16)
		switch {
		case err != nil:
			return nil, nil, errors.New("malformed ref updates")
		case n == 0:
			return read.Bytes(), updates, nil
		case n < 4:
			return nil, nil, errors.New("malformed ref updates")
		}
		payload := make([]byte, n-4)
		if _, err := io.ReadFull(body, payload); err != nil {
			return nil, nil, fmt.Errorf("incomplete ref updates: %w", err)
		}
		read.Write(payload)
		line, caps, _ := strings.Cut(strings.TrimSuffix(string(payload), "\n"), "\x00")
		switch {
		case strings.HasPrefix(line, "shallow "):
			continue
		case strings.HasPrefix(line, "push-cert"):
			return nil, nil, errors.New("signed pushes are not supported")
		}
		fields := strings.Split(line, " ")
		if len(fields) != 3 || !objectID(fields[0]) || !objectID(fields[1]) || !strings.HasPrefix(fields[2], "refs/") {
			return nil, nil, errors.New("malformed ref update")
		}
		u := refUpdate{old: fields[0], new: fields[1], ref: fields[2]}
		if len(updates) == 0 {
			u.capabilities = strings.Fields(caps)
		}
		updates = append(updates, u)
	}
}

// objectID reports whether s is a SHA-1 or SHA-256 object ID as git sends it.
func objectID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// refusal says why the session may not make an update: only its offered
// branch may change, and it may not be deleted.
func (p sessionProxy) refusal(u refUpdate) string {
	switch {
	case p.branch == "":
		return "this session was offered no branch to push to"
	case u.ref != "refs/heads/"+p.branch:
		return "this session may push only refs/heads/" + p.branch
	case u.deletes():
		return "this session may not delete its branch"
	}
	return ""
}

// refuseUpdates answers a push with a refused update and reports whether it
// did. The client asked for a report, so git shows each ref's reason as
// "[remote rejected]"; one that didn't gets 403. Nothing reaches GitHub: a
// push is refused whole, as GitHub would apply the other updates.
func (p sessionProxy) refuseUpdates(w http.ResponseWriter, r *http.Request, updates []refUpdate) bool {
	reasons := make([]string, len(updates))
	refused := false
	for i, u := range updates {
		reasons[i] = p.refusal(u)
		refused = refused || reasons[i] != ""
	}
	if !refused {
		return false
	}
	// Read what the client still sends, so it gets to read the report.
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<20))
	caps := updates[0].capabilities
	has := func(c string) bool { return slices.Contains(caps, c) }
	if !has("report-status") && !has("report-status-v2") {
		first := reasons[0]
		for _, reason := range reasons {
			if reason != "" {
				first = reason
				break
			}
		}
		http.Error(w, "push refused: "+first, http.StatusForbidden)
		return true
	}
	var report bytes.Buffer
	report.WriteString(pktLine("unpack ok\n"))
	for i, u := range updates {
		reason := reasons[i]
		if reason == "" {
			reason = "not pushed: another ref of this push was refused"
		}
		report.WriteString(pktLine("ng " + u.ref + " beekeeper: " + reason + "\n"))
	}
	report.WriteString("0000")
	body := report.String()
	switch {
	case has("side-band-64k"):
		body = sideband(body, 65520) + "0000"
	case has("side-band"):
		body = sideband(body, 1000) + "0000"
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, body)
	return true
}

func pktLine(payload string) string { return fmt.Sprintf("%04x%s", len(payload)+4, payload) }

// sideband frames data in band 1 packets no longer than limit.
func sideband(data string, limit int) string {
	var b strings.Builder
	for chunk := limit - 5; data != ""; data = data[min(chunk, len(data)):] {
		b.WriteString(pktLine("\x01" + data[:min(chunk, len(data))]))
	}
	return b.String()
}
