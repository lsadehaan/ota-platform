package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/pkg/globalplatform"
)

const maxCAPSize = 10 << 20

type capFileView struct {
	ID          uuid.UUID       `json:"id"`
	Filename    string          `json:"filename"`
	AID         string          `json:"aid"`
	FileSize    int             `json:"file_size"`
	SHA256Hash  string          `json:"sha256_hash"`
	LoadFileHex string          `json:"load_file_hex"`
	Sections    json.RawMessage `json:"sections"`
	UploadedBy  *string         `json:"uploaded_by"`
	CreatedAt   time.Time       `json:"created_at"`
}

func capView(f db.CAPFile) capFileView {
	sections := f.Sections
	if len(sections) == 0 {
		sections = json.RawMessage("{}")
	}
	return capFileView{ID: f.ID, Filename: f.Filename, AID: strings.ToLower(f.AID), FileSize: f.FileSize,
		SHA256Hash: f.SHA256Hash, LoadFileHex: strings.ToLower(f.LoadFileHex), Sections: sections,
		UploadedBy: f.UploadedBy, CreatedAt: f.CreatedAt.UTC()}
}

func (a *API) loadCAP(c *gin.Context, withData bool) (db.CAPFile, error) {
	var f db.CAPFile
	id, err := pathUUID(c, "id")
	if err != nil {
		return f, err
	}
	q := a.db.WithContext(c.Request.Context())
	if !withData {
		q = q.Omit("file_data")
	}
	if err := q.First(&f, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return f, errNotFound("No CAP file with this ID.")
		}
		return f, err
	}
	return f, nil
}

func (a *API) listCAPFiles(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	q := a.db.WithContext(c.Request.Context()).Model(&db.CAPFile{})
	var total int64
	if err := q.Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	var files []db.CAPFile
	if err := q.Omit("file_data").Order("created_at DESC").Offset(p.offset()).Limit(p.Size).Find(&files).Error; err != nil {
		a.fail(c, err)
		return
	}
	out := make([]capFileView, 0, len(files))
	for _, f := range files {
		out = append(out, capView(f))
	}
	listResponse(c, out, total, p)
}

func (a *API) uploadCAPFile(c *gin.Context) {
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		a.fail(c, errBadRequest("Send the CAP file as the multipart field \"file\"."))
		return
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxCAPSize+1))
	if err != nil {
		a.fail(c, err)
		return
	}
	if len(data) > maxCAPSize {
		a.fail(c, errInvalid("The CAP file is larger than 10 MB."))
		return
	}
	parsed, err := globalplatform.ParseCAPFile(data, header.Filename)
	if err != nil {
		a.fail(c, errInvalid("This is not a valid CAP file: %v", err))
		return
	}
	sections, err := json.Marshal(parsed.SectionSizes())
	if err != nil {
		a.fail(c, err)
		return
	}
	sum := sha256.Sum256(data)
	uploader := currentPrincipal(c).actor()
	rec := db.CAPFile{
		ID: uuid.New(), Filename: header.Filename, AID: hex.EncodeToString(parsed.AID), FileData: data,
		FileSize: len(data), SHA256Hash: hex.EncodeToString(sum[:]), LoadFileHex: hex.EncodeToString(parsed.LoadFile),
		Sections: sections, UploadedBy: &uploader,
	}
	if err := a.db.WithContext(c.Request.Context()).Create(&rec).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusCreated, capView(rec))
}

func (a *API) getCAPFile(c *gin.Context) {
	f, err := a.loadCAP(c, false)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, capView(f))
}

func (a *API) deleteCAPFile(c *gin.Context) {
	f, err := a.loadCAP(c, false)
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	var n int64
	if err := a.db.WithContext(ctx).Model(&db.Campaign{}).Where("cap_file_id = ?", f.ID).Count(&n).Error; err != nil {
		a.fail(c, err)
		return
	}
	if n > 0 {
		a.fail(c, errConflict("Campaigns use this CAP file."))
		return
	}
	if err := a.db.WithContext(ctx).Delete(&db.CAPFile{}, "id = ?", f.ID).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": f.ID})
}

func (a *API) previewCAPAPDUs(c *gin.Context) {
	f, err := a.loadCAP(c, false)
	if err != nil {
		a.fail(c, err)
		return
	}
	maxBlock := 0xD8
	if v := c.Query("max_block_size"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 255 {
			a.fail(c, errBadRequest("max_block_size must be 1–255."))
			return
		}
		maxBlock = n
	}
	loadFile, err := hex.DecodeString(f.LoadFileHex)
	if err != nil {
		a.fail(c, err)
		return
	}
	aid, err := hex.DecodeString(f.AID)
	if err != nil {
		a.fail(c, err)
		return
	}
	isd, _ := hex.DecodeString("a000000003000000")
	type apdu struct {
		Type string `json:"type"`
		APDU string `json:"apdu"`
	}
	blocks := globalplatform.BuildLoadBlockAPDUs(loadFile, maxBlock)
	apdus := make([]apdu, 0, len(blocks)+2)
	apdus = append(apdus, apdu{"INSTALL_FOR_LOAD", lowerHex(globalplatform.BuildInstallForLoadAPDU(aid, isd))})
	for i, b := range blocks {
		t := "LOAD_BLOCK"
		if i == len(blocks)-1 {
			t = "LOAD_BLOCK_LAST"
		}
		apdus = append(apdus, apdu{t, lowerHex(b)})
	}
	apdus = append(apdus, apdu{"DELETE", lowerHex(globalplatform.BuildDeleteAPDU(aid, true))})
	single(c, http.StatusOK, gin.H{
		"cap_file_id": f.ID, "aid": strings.ToLower(f.AID), "max_block_size": maxBlock,
		"total_apdus": len(apdus), "apdus": apdus,
	})
}
