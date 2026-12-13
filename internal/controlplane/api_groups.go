package controlplane

import (
	"encoding/json"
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
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	Description *string    `json:"description"`
	CreatedAt   time.Time  `json:"created_at"`
	MemberCount int64      `json:"member_count"`
	Rule        *groupRule `json:"rule" gorm:"serializer:json"`
}

const cardGroupSelect = `
	SELECT g.id, g.name, g.description, g.created_at, g.rule,
	       (SELECT count(*) FROM card_group_members m WHERE m.card_group_id = g.id) AS member_count
	FROM card_groups g`

type cardGroupFields struct {
	Name        *string    `json:"name"`
	Description *string    `json:"description"`
	Rule        *groupRule `json:"rule"`
}

// groupRule selects a group's cards by their data instead of a member list:
// active cards whose ICCID is in the range (same length), whose IMSI starts
// with the prefix and that have the profile. Empty fields match everything;
// at least one is needed.
type groupRule struct {
	ICCIDFrom  string `json:"iccid_from,omitempty"`
	ICCIDTo    string `json:"iccid_to,omitempty"`
	IMSIPrefix string `json:"imsi_prefix,omitempty"`
	ProfileID  string `json:"profile_id,omitempty"`
}

// check normalises and validates the rule.
func (r *groupRule) check() error {
	r.ICCIDFrom, r.ICCIDTo, r.IMSIPrefix = strings.TrimSpace(r.ICCIDFrom), strings.TrimSpace(r.ICCIDTo), strings.TrimSpace(r.IMSIPrefix)
	for _, v := range []struct{ name, val string }{{"iccid_from", r.ICCIDFrom}, {"iccid_to", r.ICCIDTo}, {"imsi_prefix", r.IMSIPrefix}} {
		if v.val != "" && !isDigitString(v.val) {
			return errInvalid("%s must be digits.", v.name)
		}
	}
	if r.ICCIDFrom != "" && r.ICCIDTo != "" {
		if len(r.ICCIDFrom) != len(r.ICCIDTo) {
			return errInvalid("iccid_from and iccid_to must have the same number of digits.")
		}
		if r.ICCIDFrom > r.ICCIDTo {
			return errInvalid("iccid_from must not be above iccid_to.")
		}
	}
	if len(r.IMSIPrefix) > 15 {
		return errInvalid("imsi_prefix has at most 15 digits.")
	}
	if r.ProfileID != "" {
		if _, err := uuid.Parse(r.ProfileID); err != nil {
			return errInvalid("profile_id is not a valid ID.")
		}
	}
	if *r == (groupRule{}) {
		return errInvalid("A rule needs at least one of iccid_from, iccid_to, imsi_prefix or profile_id.")
	}
	return nil
}

func isDigitString(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// where is the SQL condition on cards c for the rule.
func (r *groupRule) where() (string, []any) {
	conds := []string{"c.status = 'active'"}
	var args []any
	if r.ICCIDFrom != "" {
		conds = append(conds, "length(c.iccid) = ? AND c.iccid >= ?")
		args = append(args, len(r.ICCIDFrom), r.ICCIDFrom)
	}
	if r.ICCIDTo != "" {
		conds = append(conds, "length(c.iccid) = ? AND c.iccid <= ?")
		args = append(args, len(r.ICCIDTo), r.ICCIDTo)
	}
	if r.IMSIPrefix != "" {
		conds = append(conds, "c.imsi LIKE ?")
		args = append(args, r.IMSIPrefix+"%")
	}
	if r.ProfileID != "" {
		conds = append(conds, "c.profile_id = ?")
		args = append(args, r.ProfileID)
	}
	return strings.Join(conds, " AND "), args
}

// groupMembersWhere is the condition on cards c for the group's cards: its
// rule, or its member list.
func groupMembersWhere(id uuid.UUID, rule *groupRule) (string, []any) {
	if rule != nil {
		return rule.where()
	}
	return "c.id IN (SELECT card_id FROM card_group_members WHERE card_group_id = ?)", []any{id}
}

// countRuleMembers fills member_count of rule groups.
func (a *API) countRuleMembers(c *gin.Context, rows []cardGroupView) error {
	for i := range rows {
		rows[i].CreatedAt = rows[i].CreatedAt.UTC()
		if rows[i].Rule == nil {
			continue
		}
		where, args := rows[i].Rule.where()
		if err := a.db.WithContext(c.Request.Context()).Raw("SELECT count(*) FROM cards c WHERE "+where, args...).
			Scan(&rows[i].MemberCount).Error; err != nil {
			return err
		}
	}
	return nil
}

func (a *API) cardGroupView(c *gin.Context, id uuid.UUID) (cardGroupView, error) {
	var rows []cardGroupView
	if err := a.db.WithContext(c.Request.Context()).Raw(cardGroupSelect+" WHERE g.id = ?", id).Scan(&rows).Error; err != nil {
		return cardGroupView{}, err
	}
	if len(rows) == 0 {
		return cardGroupView{}, errNotFound("No card group with this ID.")
	}
	if err := a.countRuleMembers(c, rows); err != nil {
		return cardGroupView{}, err
	}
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
	if err := a.countRuleMembers(c, rows); err != nil {
		a.fail(c, err)
		return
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
	if req.Rule != nil {
		if err := req.Rule.check(); err != nil {
			a.fail(c, err)
			return
		}
		rule, _ := json.Marshal(req.Rule)
		g.Rule = rule
	}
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
	// A rule group can hold millions of cards: the first 1000 are shown.
	where, args := groupMembersWhere(id, v.Rule)
	members, err := a.cardViews(c.Request.Context(), "WHERE "+where+" ORDER BY c.iccid LIMIT 1000", args...)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{
		"id": v.ID, "name": v.Name, "description": v.Description, "created_at": v.CreatedAt,
		"member_count": v.MemberCount, "members": members, "rule": v.Rule,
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
	cur, err := a.cardGroupView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	updates := map[string]any{}
	if req.Rule != nil {
		if cur.Rule == nil {
			a.fail(c, errConflict("This group lists its cards; a group by rule is created as one."))
			return
		}
		if err := req.Rule.check(); err != nil {
			a.fail(c, err)
			return
		}
		rule, _ := json.Marshal(req.Rule)
		updates["rule"] = rule
	}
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
	if err := a.db.WithContext(c.Request.Context()).Select("id", "rule").First(&g, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return id, nil, errNotFound("No card group with this ID.")
		}
		return id, nil, err
	}
	if len(g.Rule) > 0 {
		return id, nil, errConflict("This group takes its cards by rule; change the rule instead.")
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
