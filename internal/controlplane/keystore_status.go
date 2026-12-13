package controlplane

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// keystoreStatus is what the key import page shows about the key store: how
// keys are protected and how many there are. No key material.
type keystoreStatus struct {
	Backend      string     `json:"backend"`
	MasterKeyID  string     `json:"master_key_id"`
	Keys         int64      `json:"keys"`
	Cards        int64      `json:"cards"`
	Imports      int64      `json:"imports"`
	LastImportAt *time.Time `json:"last_import_at"`
}

func (a *API) getKeystoreStatus(c *gin.Context) {
	st := keystoreStatus{Backend: a.keys.Backend(), MasterKeyID: a.keys.MasterKeyID()}
	ctx := c.Request.Context()
	if err := a.db.WithContext(ctx).Raw(`SELECT count(*), count(DISTINCT card_id) FROM card_keys`).Row().Scan(&st.Keys, &st.Cards); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Raw(`SELECT count(*), max(created_at) FROM key_import_batches`).Row().Scan(&st.Imports, &st.LastImportAt); err != nil {
		a.fail(c, err)
		return
	}
	st.LastImportAt = utcPtr(st.LastImportAt)
	single(c, http.StatusOK, st)
}
