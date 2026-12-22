// Package demo writes a deterministic event tape through the production reducer.
package demo

import (
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/scheduler"
	"fmt"
	"strings"
	"time"
)

var Limits = scheduler.Limits{Slots: 6, FreeMiB: 12288, SlotMiB: 1024, Quota: map[string]int{"Codex": 68, "Neon": 42, "Devin": 4}}

func Seed(b *book.Book) error {
	start := time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC).UnixMilli()
	sha := strings.Repeat("39acafe2", 5)
	base := strings.Repeat("b", 40)
	ids := []string{"sound", "atlas", "agent-catalog"}
	titles := []string{"Сохранить динамику записи", "Перестроить маршруты", "Ускорить поиск"}
	outcomes := []string{"Пики целы, громкость выровнена без перегрузки.", "Перекрытые участки не попадают в маршрут.", "Поиск по архиву занимает меньше секунды."}
	names := []string{"Разбор сигнала", "Баланс каналов", "Контроль пиков", "Спектр шума", "Слепое сравнение", "Экспорт мастера", "Граф дорог", "Новая карта", "Кэш адресов", "Индекс архива", "Поиск по датам", "Язык выдачи", "Словарь тегов"}
	roles := []string{"worker", "check", "check", "check", "critic", "release", "worker", "release", "worker", "worker", "release", "worker", "worker"}
	deps := [][]string{nil, {"T01"}, {"T01"}, {"T01"}, {"T02", "T03", "T04"}, {"T05"}, nil, {"T07"}, nil, nil, {"T10"}, nil, nil}
	machines := []string{"cloud-worker", "cloud-hub", "laptop", "cloud-brain", "reserve"}
	err := b.Change(start, "intake", func(x *book.Tx) error {
		for i, id := range ids {
			x.Put(book.Project{ID: id, Name: []string{"Студия", "Атлас", "Архив"}[i], Slots: 4, Rank: i + 1, Push: true})
			r, e := x.Intake(id, titles[i], outcomes[i], "", i+1)
			if e != nil {
				return e
			}
			r.Status = "active"
			x.Put(r)
		}
		for i, name := range names {
			project := 0
			if i >= 6 {
				project = 1
			}
			if i >= 9 {
				project = 2
			}
			id := fmt.Sprintf("T%02d", i+1)
			status := "queued"
			if len(deps[i]) > 0 {
				status = "waiting_deps"
			}
			x.Put(book.Task{ID: id, Title: name, Request: fmt.Sprint("R", project+1), Project: ids[project], Role: roles[i], Priority: []int{2, 3, 4, 3, 1, 1, 2, 2, 3, 3, 3, 4, 2}[i], Status: status, Deps: deps[i], Created: x.At, Effort: "high", SHA: sha, Branch: id, Max: 3, Release: "not_required"})
		}
		return nil
	})
	if err != nil {
		return err
	}
	type span struct {
		n, a, z, m   int
		role, status string
	}
	runs := []span{{1, 1, 8, 0, "worker", "ok"}, {2, 9, 21, 1, "check", "ok"}, {3, 9, 18, 0, "check", "fail"}, {3, 19, 28, 0, "worker", "ok"}, {3, 29, 34, 0, "check", "fail"}, {4, 9, 0, 2, "check", ""}, {7, 2, 12, 3, "worker", "ok"}, {8, 13, 21, 0, "worker", "ok"}, {8, 22, 26, 3, "check", "ok"}, {8, 27, 31, 1, "critic", "ok"}, {10, 1, 6, 1, "worker", "rate_limited"}, {10, 7, 12, 2, "worker", "ok"}, {11, 13, 18, 2, "worker", "ok"}, {11, 19, 24, 1, "check", "ok"}, {11, 25, 30, 3, "critic", "ok"}}
	for minute := 1; minute <= 36; minute++ {
		var rollbackBinding book.ReleaseBinding
		if minute == 31 {
			var err error
			rollbackBinding, err = seedSimulatedRollback(b, start+int64(minute)*60000, "T08", "run7", "run8", "run9", base, sha)
			if err != nil {
				return err
			}
		}
		kind := "progress"
		if minute == 18 || minute == 34 {
			kind = "rework"
		}
		if minute == 31 || minute == 30 {
			kind = "release"
		}
		err = b.Change(start+int64(minute)*60000, kind, func(x *book.Tx) error {
			for i, v := range runs {
				if v.a != minute && v.z != minute {
					continue
				}
				id := fmt.Sprintf("run%d", i)
				t := x.Tasks[fmt.Sprintf("T%02d", v.n)]
				if minute == v.a {
					r := book.Run{ID: id, Task: t.ID, Machine: machines[v.m], Role: v.role, Start: x.At, Status: "running", Attempt: t.Rework + 1, AttemptID: fmt.Sprintf("A%d", t.Rework+1), Rework: t.Rework > 0, SHA: sha, Provider: "codex", Model: "gpt-6.3-astra", Family: "openai"}
					t.Status = "running"
					if v.role == "critic" {
						r.Provider = "agy"
						r.Family = "google"
						r.Model = "gemini-4-neon"
						t.Status = "reviewing"
					}
					if v.role == "check" {
						t.Status = "checking"
					}
					x.Put(r)
					x.Put(t)
					continue
				}
				r := x.Runs[id]
				if minute == 31 && v.role == "critic" {
					p, e := x.ReleaseProof(rollbackBinding)
					if e != nil {
						return e
					}
					if e := release.Record(x, p); e != nil {
						return e
					}
					continue
				}
				r.End = x.At
				r.Status = v.status
				r.Verdict = "DONE"
				t.Status = "done"
				if t.Role == "release" {
					t.Status = "checking"
				}
				if r.Role == "critic" {
					r.Verdict = "APPROVE"
				}
				if v.status == "rate_limited" {
					r.Limit = true
					r.Exit = 1
					t.Status = "queued"
				}
				if v.role == "check" {
					f := book.Check{ID: r.ID, Run: r.ID, Path: []string{"signal_test.go", "route_test.go", "search_test.go"}[x.Projects[t.Project].Rank-1], SHA: sha, Duration: r.End - r.Start, CPU: int64(1320 + i*313), MiB: int64(148 + i*21), Passed: 18}
					if v.status == "fail" {
						f.Failure = "TestPeakMargin"
						f.Exit = 1
						f.Failed = 1
						r.Exit = 1
						r.Error = "P1 · Превышен уровень пика"
						t.Status = "rework"
						t.Rework++
						if t.Returned == 0 {
							t.Returned = x.At
						}
					}
					x.Put(f)
				}
				x.Put(r)
				x.Put(t)
				if v.role == "critic" {
					p := book.Proof{Task: t.ID, AttemptID: r.AttemptID, SHA: sha, Hygiene: sha, Base: base, Main: base, Worker: fmt.Sprint("run", i-2), L1: fmt.Sprint("run", i-1), Files: 1, L2: id, Merge: sha, Push: sha, CI: sha, Deploy: sha, Smoke: sha}
					if e := release.Record(x, p); e != nil {
						return e
					}
				}
			}
			if minute == 30 {
				r := x.Requests["R3"]
				r.Status = "active"
				r.Closed = 0
				x.Put(r)
			}
			if minute == 4 {
				if e := x.Ask(x.Tasks["T12"], "decision", "Как поступить с выбором языка выдачи?", false); e != nil {
					return e
				}
			}
			if minute >= 30 {
				for i, m := range machines {
					v := book.Sample{ID: fmt.Sprint(m, minute), Machine: m, Role: []string{"Исполнение", "Диспетчер", "Проверки", "Приёмка", "Резерв"}[i], At: x.At, Heartbeat: x.At, Online: i < 4, CPU: 9 + float64((i*29+minute*7)%84), Other: 7, Total: 32000, Free: int64(12740 - i*2400), Disk: float64(26 + i*13), Runs: map[string]book.Usage{}}
					for _, r := range x.Runs {
						if r.Machine == m && r.End == 0 {
							v.Runs[r.ID] = book.Usage{CPU: max(0, v.CPU-7), MiB: 748}
						}
					}
					x.Put(v)
				}
			}
			x.Put(book.Queue{ID: fmt.Sprint(minute), At: x.At, Rows: scheduler.Rank(x.State, Limits), Slots: 6, Free: 12288, Quota: Limits.Quota})
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func seedSimulatedRollback(b *book.Book, releaseAt int64, taskID, workerID, checkID, criticID, base, sha string) (book.ReleaseBinding, error) {
	rev := strings.Repeat("d", 40)
	dig := func(ch string) string { return strings.Repeat(ch, 64) }
	at := releaseAt - 25
	var critic book.Run
	if err := b.Change(at, "release_step", func(x *book.Tx) error {
		t := x.Tasks[taskID]
		r := x.Runs[criticID]
		r.End, r.Status, r.Verdict = x.At, "ok", "APPROVE"
		t.Status = "releasing"
		x.Put(r)
		x.Put(t)
		critic = r
		return nil
	}); err != nil {
		return book.ReleaseBinding{}, err
	}
	var step book.ReleaseStep
	at++
	if err := b.Change(at, "release_step", func(x *book.Tx) error {
		t := x.Tasks[taskID]
		cand := book.Proof{Task: t.ID, AttemptID: critic.AttemptID, SHA: sha, Hygiene: sha, Base: base, Main: base, Branch: "main", Worker: workerID, L1: checkID, Files: 1, L2: critic.ID}
		step = book.NewReleaseCandidate(t, cand, dig("1"), x.At)
		return x.PutReleaseStep(step)
	}); err != nil {
		return book.ReleaseBinding{}, err
	}
	for _, s := range []struct {
		stage string
		ev    book.ReleaseEvidence
	}{
		{book.ReleaseMerge, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: sha, Remote: base, Deployed: base}, EvidenceSHA256: dig("2")}},
		{book.ReleasePush, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: sha, Remote: sha, Deployed: base}, EvidenceSHA256: dig("3")}},
		{book.ReleaseCI, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: sha, Remote: sha, Deployed: base}, EvidenceSHA256: dig("4")}},
		{book.ReleaseDeploy, book.ReleaseEvidence{Outcome: book.ReleaseFailed, Observed: book.ReleaseHeads{Local: sha, Remote: sha, Deployed: base}, EvidenceSHA256: dig("5"), FailureCode: "RELEASE_DEPLOY", FailureDigest: dig("6"), LogSHA256: dig("7")}},
		{book.ReleaseCompensate, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: sha, Remote: sha, Deployed: base}, EvidenceSHA256: dig("8"), RollbackCommit: rev, TreeEqual: true}},
		{book.ReleaseRevertFF, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: rev, Remote: sha, Deployed: base}, EvidenceSHA256: dig("9")}},
		{book.ReleaseRevertPush, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: rev, Remote: rev, Deployed: base}, EvidenceSHA256: dig("a")}},
		{book.ReleaseRestore, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: rev, Remote: rev, Deployed: base}, EvidenceSHA256: dig("b")}},
		{book.ReleaseProbe, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: rev, Remote: rev, Deployed: base}, EvidenceSHA256: dig("c")}},
	} {
		at++
		if err := b.Change(at, "release_step", func(x *book.Tx) error {
			step = step.Intent(s.stage, x.At)
			return x.PutReleaseStep(step)
		}); err != nil {
			return book.ReleaseBinding{}, err
		}
		at++
		if err := b.Change(at, "release_step", func(x *book.Tx) error {
			step = step.Result(s.ev, x.At)
			return x.PutReleaseStep(step)
		}); err != nil {
			return book.ReleaseBinding{}, err
		}
	}
	return step.ReleaseBinding, nil
}
