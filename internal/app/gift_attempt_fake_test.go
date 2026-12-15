package app

import (
	"context"
	"errors"
	"sort"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/storage"
)

// ReserveGiftAttempt повторяет атомарную проверку настоящего хранилища на
// изолированных данных двойника: активная попытка по подарку или любому
// известному аккаунту получателя исключает вторую выдачу.
func (s *fakeStore) ReserveGiftAttempt(_ context.Context, code string, tgID int64, now time.Time, plannedExpire string) (storage.GiftReserveResult, error) {
	var res storage.GiftReserveResult
	s.mu.Lock()
	defer s.mu.Unlock()
	if tgID == 0 {
		return res, errors.New("storage: пустой получатель подарка")
	}
	inv := s.invites[code]
	if inv == nil || !inv.Gift() {
		res.Status = storage.GiftReserveInvalid
		return res, nil
	}
	cp := *inv
	res.Invite = &cp
	switch inv.GiftStatus(now) {
	case model.GiftStatusAvailable:
	case model.GiftStatusRevoked:
		res.Status = storage.GiftReserveRevoked
		return res, nil
	case model.GiftStatusExpired:
		res.Status = storage.GiftReserveExpired
		return res, nil
	case model.GiftStatusActivated:
		res.Status = storage.GiftReserveActivated
		return res, nil
	default:
		res.Status = storage.GiftReserveInvalid
		return res, nil
	}
	if att := s.giftAttempts[code]; att != nil {
		cpAtt := *att
		res.Attempt = &cpAtt
		if att.State == model.GiftAttemptActivated {
			res.Status = storage.GiftReserveActivated
		} else {
			res.Status = storage.GiftReserveChecking
		}
		return res, nil
	}
	hist, err := s.giftHistoryLocked(tgID)
	if err != nil {
		return res, err
	}
	if hist.Blocked {
		res.Status = storage.GiftReserveBlocked
		return res, nil
	}
	if hist.Subscribed || hist.GiftUsed {
		res.Status = storage.GiftReserveSubscribed
		return res, nil
	}
	if hist.TrialUsed {
		res.Status = storage.GiftReserveTrial
		return res, nil
	}
	for _, id := range hist.IDs {
		if id != 0 && s.giftAttemptAccounts[id] != "" {
			res.Status = storage.GiftReserveBusy
			return res, nil
		}
	}
	if s.giftAttempts == nil {
		s.giftAttempts = map[string]*model.GiftAttempt{}
	}
	if s.giftAttemptAccounts == nil {
		s.giftAttemptAccounts = map[int64]string{}
	}
	ids := append([]int64(nil), hist.IDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if id != 0 {
			s.giftAttemptAccounts[id] = code
		}
	}
	nowStr := now.UTC().Format(time.RFC3339)
	att := &model.GiftAttempt{
		Code:          code,
		TelegramID:    tgID,
		State:         model.GiftAttemptReserved,
		PlannedExpire: plannedExpire,
		StartedAt:     nowStr,
		UpdatedAt:     nowStr,
	}
	s.giftAttempts[code] = att
	cpAtt := *att
	res.Status = storage.GiftReserveOK
	res.Attempt = &cpAtt
	return res, nil
}

func (s *fakeStore) GiftAttempt(_ context.Context, code string) (*model.GiftAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	att := s.giftAttempts[code]
	if att == nil {
		return nil, nil
	}
	cp := *att
	return &cp, nil
}

func (s *fakeStore) PendingGiftAttempts(_ context.Context, limit int) ([]model.GiftAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []model.GiftAttempt
	for _, att := range s.giftAttempts {
		if att.State == model.GiftAttemptReserved || att.State == model.GiftAttemptUncertain {
			out = append(out, *att)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].Code < out[j].Code
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *fakeStore) MarkGiftAttemptUncertain(_ context.Context, code string, tgID int64, at string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	att := s.giftAttempts[code]
	if att == nil || att.TelegramID != tgID {
		return errors.New("storage: попытка активации не найдена")
	}
	if att.State == model.GiftAttemptActivated {
		return errors.New("storage: подарок уже активирован")
	}
	att.State = model.GiftAttemptUncertain
	att.UpdatedAt = at
	return nil
}

func (s *fakeStore) ReleaseGiftAttempt(_ context.Context, code string, tgID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	att := s.giftAttempts[code]
	if att == nil {
		return nil
	}
	if att.TelegramID != tgID {
		return errors.New("storage: попытка принадлежит другому получателю")
	}
	if att.State == model.GiftAttemptActivated {
		return errors.New("storage: активированный подарок не освобождается")
	}
	delete(s.giftAttempts, code)
	for id, c := range s.giftAttemptAccounts {
		if c == code {
			delete(s.giftAttemptAccounts, id)
		}
	}
	return nil
}

func (s *fakeStore) CompleteGiftActivation(_ context.Context, code string, tgID int64, activatedAt, expireAt string) (*model.Invite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	att := s.giftAttempts[code]
	inv := s.invites[code]
	if att == nil || att.TelegramID != tgID || inv == nil || !inv.Gift() {
		return nil, errors.New("storage: попытка активации не найдена")
	}
	if att.State == model.GiftAttemptActivated {
		if inv.GiftRecipient != tgID {
			return nil, errors.New("storage: подарок активирован другим получателем")
		}
		cp := *inv
		return &cp, nil
	}
	if inv.GiftRecipient != 0 && inv.GiftRecipient != tgID {
		return nil, errors.New("storage: подарок уже закреплён за другим получателем")
	}
	inv.GiftState = model.GiftStateActivated
	inv.GiftRecipient = tgID
	inv.GiftActivatedAt = activatedAt
	if inv.Used == 0 {
		inv.Used = 1
	}
	att.State = model.GiftAttemptActivated
	att.ActivatedAt = activatedAt
	att.PlannedExpire = expireAt
	att.UpdatedAt = activatedAt
	if s.users == nil {
		s.users = map[int64]*model.User{}
	}
	u := s.users[tgID]
	if u == nil {
		u = &model.User{TelegramID: tgID}
		s.users[tgID] = u
	}
	u.Whitelisted = true
	if u.TrialUsedAt == "" {
		u.TrialUsedAt = activatedAt
	}
	u.SubExpireAt = expireAt
	u.NotifyKind = "gift"
	u.NotifySent = ""
	u.GiftEntry = false
	cp := *inv
	return &cp, nil
}
