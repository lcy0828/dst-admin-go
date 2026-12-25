package automation

import (
	"testing"
	"time"

	"dont/internal/jobs"
)

func TestScheduledRetryRechecksTaskAndGroup(t *testing.T) {
	for _, change := range []string{"remove_room", "change_task", "pause_group"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			executor := &automationTestExecutor{failures: 1, started: make(chan struct{}, 2), release: make(chan struct{})}
			service, store, jobService := newAutomationTestService(t, executor)
			group, _ := createAutomationFixture(t, service)
			task, err := service.CreateTask("room", TaskInput{GroupID: group.ID, Name: "Stop", Enabled: true,
				Schedule: "0 0 * * *", Action: ActionRoomStop, RetryTimes: 1, RetryInterval: 1, TimeoutSeconds: 60})
			if err != nil {
				t.Fatal(err)
			}
			job, err := service.RunTask("room", task.ID, TriggerSchedule)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-executor.started:
			case <-time.After(3 * time.Second):
				close(executor.release)
				t.Fatal("first attempt did not start")
			}
			switch change {
			case "remove_room":
				err = store.DeleteRoomTasks("room")
			case "change_task":
				task.Schedule = "0 1 * * *"
				_, err = service.updateTask(task)
			case "pause_group":
				_, err = service.UpdateGroup("room", group.ID, GroupInput{Name: group.Name, Enabled: false, ExpectedRevision: group.Revision})
			}
			close(executor.release)
			if err != nil {
				t.Fatal(err)
			}
			final := waitAutomationJob(t, jobService, job.ID)
			if final.Status != jobs.StatusCanceled || len(executor.started) != 0 {
				t.Fatalf("obsolete stop job ran again: %+v", final)
			}
			runs, err := store.Runs("room", RunFilter{TaskID: task.ID, Limit: 5})
			if err != nil || len(runs.Items) != 1 || runs.Items[0].Status != RunCanceled || runs.Items[0].RetryCount != 0 ||
				runs.Items[0].Error != "temporary failure" {
				t.Fatalf("unexpected history: %+v %v", runs, err)
			}
			if change == "change_task" {
				if current, err := store.Task("room", task.ID); err != nil || current.LastRunAt != nil {
					t.Fatalf("old execution altered new schedule: %+v %v", current, err)
				}
			}
		})
	}
}

func TestOldCronCannotStartEditedTaskAndManualRunCanUsePausedGroup(t *testing.T) {
	executor := &automationTestExecutor{}
	service, _, jobService := newAutomationTestService(t, executor)
	group, task := createAutomationFixture(t, service)
	original := task.Revision
	task.Action = ActionRoomStop
	if _, err := service.updateTask(task); err != nil {
		t.Fatal(err)
	}
	if err := service.runScheduledTask("room", task.ID, original); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateGroup("room", group.ID, GroupInput{Name: group.Name, Enabled: false, ExpectedRevision: group.Revision}); err != nil {
		t.Fatal(err)
	}
	job, err := service.RunTask("room", task.ID, TriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	if result := waitAutomationJob(t, jobService, job.ID); result.Status != jobs.StatusSucceeded || executor.attempts != 1 {
		t.Fatalf("wrong execution count=%d status=%v", executor.attempts, result.Status)
	}
}
