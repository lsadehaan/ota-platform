package controlplane

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

type cardGroupView struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description *string   `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	MemberCount int64     `json:"member_count"`
}

const cardGroupSelect = `
	SELECT g.id, g.name, g.description, g.created_at,
	       (SELECT count(*) FROM card_group_members m WHERE m.card_group_id = g.id) AS member_count
	FROM card_groups g`

type cardGroupFields struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
}

func (a *API) cardGroupView(c *gin.Context, id uuid.UUID) (cardGroupView, error) {
	var rows []cardGroupView
	if err := a.db.WithContext(c.Request.Context()).Raw(cardGroupSelect+" WHERE g.id = ?", id).Scan(&rows).Error; err != nil {
		return cardGroupView{}, err
	}
	if len(rows) == 0 {
		return cardGroupView{}, errNotFound("No card group with this ID.")
	}
	rows[0].CreatedAt = rows[0].CreatedAt.UTC()
	return rows[0], nil
}

func (a *API) listCardGroups(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	var total int64
	if err := a.db.WithContext(ctx).Model(&db.CardGroup{}).Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	rows := []cardGroupView{}
	if err := a.db.WithContext(ctx).Raw(cardGroupSelect+" ORDER BY g.name LIMIT ? OFFSET ?", p.Size, p.offset()).Scan(&rows).Error; err != nil {
		a.fail(c, err)
		return
	}
	for i := range rows {
		rows[i].CreatedAt = rows[i].CreatedAt.UTC()
	}
	listResponse(c, rows, total, p)
}

func groupName(f cardGroupFields) (string, error) {
	if f.Name == nil || strings.TrimSpace(*f.Name) == "" {
		return "", errInvalid("Give the card group a name.")
	}
	return strings.TrimSpace(*f.Name), nil
}

func groupWriteError(err error, name string) error {
	if isUniqueViolation(err, "card_groups_name_key") {
		return errConflict("A card group named %q already exists.", name)
	}
	return err
}

func (a *API) createCardGroup(c *gin.Context) {
	var req cardGroupFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	name, err := groupName(req)
	if err != nil {
		a.fail(c, err)
		return
	}
	g := db.CardGroup{ID: uuid.New(), Name: name, Description: req.Description}
	if err := a.db.WithContext(c.Request.Context()).Omit("Members").Create(&g).Error; err != nil {
		a.fail(c, groupWriteError(err, name))
		return
	}
	v, err := a.cardGroupView(c, g.ID)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusCreated, v)
}

func (a *API) getCardGroup(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.cardGroupView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	members, err := a.cardViews(c.Request.Context(),
		"WHERE c.id IN (SELECT card_id FROM card_group_members WHERE card_group_id = ?) ORDER BY c.iccid", id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{
		"id": v.ID, "name": v.Name, "description": v.Description, "created_at": v.CreatedAt,
		"member_count": v.MemberCount, "members": members,
	})
}

func (a *API) updateCardGroup(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req cardGroupFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	if _, err := a.cardGroupView(c, id); err != nil {
		a.fail(c, err)
		return
	}
	updates := map[string]any{}
	if req.Name != nil {
		name, err := groupName(req)
		if err != nil {
			a.fail(c, err)
			return
		}
		updates["name"] = name
	}
	if req.Description != nil {
		updates["description"] = *req.Description
	}
	if len(updates) > 0 {
		if err := a.db.WithContext(c.Request.Context()).Model(&db.CardGroup{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			name, _ := updates["name"].(string)
			a.fail(c, groupWriteError(err, name))
			return
		}
	}
	v, err := a.cardGroupView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func (a *API) deleteCardGroup(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	res := a.db.WithContext(c.Request.Context()).Delete(&db.CardGroup{}, "id = ?", id)
	if res.Error != nil {
		a.fail(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		a.fail(c, errNotFound("No card group with this ID."))
		return
	}
	single(c, http.StatusOK, gin.H{"id": id})
}

func memberIDs(c *gin.Context) ([]uuid.UUID, error) {
	var req struct {
		CardIDs []string `json:"card_ids"`
	}
	if err := bindJSON(c, &req); err != nil {
		return nil, err
	}
	if len(req.CardIDs) == 0 {
		return nil, errInvalid("card_ids is empty.")
	}
	ids := make([]uuid.UUID, 0, len(req.CardIDs))
	for _, s := range req.CardIDs {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, errBadRequest("card_ids: %q is not a valid ID.", s)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (a *API) groupForMembers(c *gin.Context) (uuid.UUID, []uuid.UUID, error) {
	id, err := pathUUID(c, "id")
	if err != nil {
		return id, nil, err
	}
	ids, err := memberIDs(c)
	if err != nil {
		return id, nil, err
	}
	var g db.CardGroup
	if err := a.db.WithContext(c.Request.Context()).Select("id").First(&g, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return id, nil, errNotFound("No card group with this ID.")
		}
		return id, nil, err
	}
	return id, ids, nil
}

func (a *API) addCardGroupMembers(c *gin.Context) {
	id, ids, err := a.groupForMembers(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	res := a.db.WithContext(c.Request.Context()).Exec(`
		INSERT INTO card_group_members (card_group_id, card_id)
		SELECT ?, id FROM cards WHERE id IN ?
		ON CONFLICT DO NOTHING`, id, ids)
	if res.Error != nil {
		a.fail(c, res.Error)
		return
	}
	v, err := a.cardGroupView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": id, "added": res.RowsAffected, "member_count": v.MemberCount})
}

func (a *API) removeCardGroupMembers(c *gin.Context) {
	id, ids, err := a.groupForMembers(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	res := a.db.WithContext(c.Request.Context()).Exec(
		"DELETE FROM card_group_members WHERE card_group_id = ? AND card_id IN ?", id, ids)
	if res.Error != nil {
		a.fail(c, res.Error)
		return
	}
	v, err := a.cardGroupView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": id, "removed": res.RowsAffected, "member_count": v.MemberCount})
}
