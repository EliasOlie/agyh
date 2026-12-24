package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	hubMaxFiles      = 20 // per task
	hubUploadTimeout = 5 * time.Minute
)

// hubFile is a file of a task that the hub already has.
type hubFile struct {
	ID   string `json:"file_id"`
	Name string `json:"name"`
	Size int64  `json:"size_bytes"`
}

// shareWithHub also delivers a file sent by a running hub task to the hub.
// The file already passed the send policy. A failure goes into the task's
// result, so the assistant knows; the agent is not told to send it again
// unless nobody got it.
func (b *Bridge) shareWithHub(ctx context.Context, taskID string, f OutFile, res *FileResult) {
	b.hubMu.Lock()
	t := b.hubTasks[taskID]
	ok := t != nil && t.running && t.link != nil
	full := ok && len(t.files) >= hubMaxFiles
	b.hubMu.Unlock()
	if !ok {
		return
	}
	var sent hubFile
	err := fmt.Errorf("over %d files in this task", hubMaxFiles)
	if !full {
		sent, err = t.link.upload(ctx, taskID, f)
	}
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	if err != nil {
		b.log.Warn("file not shared with the hub", "name", f.Name, "err", err)
		t.notes = append(t.notes, fmt.Sprintf("[agyh] %s did not reach the assistant: %v", f.Name, err))
		return
	}
	t.files = append(t.files, sent)
	if res.Error != "" {
		t.notes = append(t.notes, fmt.Sprintf("[agyh] %s did not reach the owner's phone: %s", f.Name, res.Error))
		res.Error = ""
	}
	res.Sent = append(res.Sent, "hub")
}

// upload asks the hub where to put the file and sends it there. The hub's
// token goes only to the hub, never to that address.
func (h *hubLink) upload(ctx context.Context, taskID string, f OutFile) (hubFile, error) {
	ctx, cancel := context.WithTimeout(ctx, hubUploadTimeout)
	defer cancel()
	file, err := os.Open(f.Path)
	if err != nil {
		return hubFile{}, err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return hubFile{}, err
	}
	var dest struct {
		ID  string `json:"file_id"`
		URL string `json:"url"`
	}
	if err := h.post(ctx, "/agyh/tasks/"+taskID+"/files", map[string]any{"name": f.Name, "size": st.Size()}, &dest); err != nil {
		return hubFile{}, err
	}
	if err := checkHubURL(dest.URL); err != nil || dest.ID == "" {
		return hubFile{}, errors.New("the hub gave an invalid upload address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, dest.URL, file)
	if err != nil {
		return hubFile{}, errors.New("the hub gave an invalid upload address")
	}
	req.ContentLength = st.Size()
	req.Header.Set("Content-Type", f.Mime)
	client := &http.Client{CheckRedirect: h.client.CheckRedirect} // ctx sets the time limit
	resp, err := client.Do(req)
	if err != nil {
		// The address is a credential: keep it out of logs and results.
		return hubFile{}, errors.New("upload failed: " + urlErrorCause(err))
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return hubFile{}, fmt.Errorf("storage answered %s", resp.Status)
	}
	return hubFile{ID: dest.ID, Name: f.Name, Size: st.Size()}, nil
}

func urlErrorCause(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return "network error"
}
