package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateTaskMAABindingPreservesOtherFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	mgr, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.AddTask(&TaskConfig{ID: "binding-task", Name: "keep me", Executable: "game.exe", Args: []string{"--keep"}, MAAConfigID: "old", MAAConfigName: "old name"}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.UpdateTaskMAABinding("binding-task", "new", "new name"); err != nil {
		t.Fatal(err)
	}
	task := mgr.Get().Tasks[0]
	if task.MAAConfigID != "new" || task.MAAConfigName != "new name" || task.Name != "keep me" || len(task.Args) != 1 || task.Args[0] != "--keep" {
		t.Fatalf("field update changed unrelated task data: %+v", task)
	}
}

func TestDefaultConfigLocalOnly(t *testing.T) {
	// 默认配置：仅本机访问 + 未设密码
	def := DefaultConfig()
	if def.LANEnabled {
		t.Fatal("Expected LAN access to be disabled by default")
	}
	if def.AuthToken != "" {
		t.Fatal("Expected empty auth password by default")
	}
	if def.Theme != "auto" {
		t.Fatalf("Expected default theme auto, got %q", def.Theme)
	}

	// 旧配置文件缺少 lan_enabled 字段时，按默认关闭处理
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	legacy := `{"host":"0.0.0.0","port":18080,"tasks":[]}`
	if err := os.WriteFile(cfgPath, []byte(legacy), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	mgr, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	if mgr.Get().LANEnabled {
		t.Fatal("Expected LAN access to default to disabled for legacy config without lan_enabled")
	}

	// 显式写入的值覆盖默认：开启局域网并持久化后重读仍为开
	if err := mgr.UpdateLANEnabled(true); err != nil {
		t.Fatalf("UpdateLANEnabled failed: %v", err)
	}
	mgr2, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager reload failed: %v", err)
	}
	if !mgr2.Get().LANEnabled {
		t.Fatal("Expected LAN access to persist as enabled after reload")
	}
}

func TestDailyCycleCalculations(t *testing.T) {
	loc := time.Local

	// 1. 测试 ParseHourMinute
	h, m := ParseHourMinute("04:00", 0, 0)
	if h != 4 || m != 0 {
		t.Fatalf("ParseHourMinute failed: got %d:%d, want 4:0", h, m)
	}
	h, m = ParseHourMinute("invalid", 4, 30)
	if h != 4 || m != 30 {
		t.Fatalf("ParseHourMinute fallback failed: got %d:%d, want 4:30", h, m)
	}

	// 2. 测试 GetCycleStartTime
	// 场景 A: 当前时间 10月10日 05:00，刷新时间 04:00 -> 周期起始为 10月10日 04:00
	nowA := time.Date(2026, 10, 10, 5, 0, 0, 0, loc)
	cycleA := GetCycleStartTime("04:00", nowA)
	expectedA := time.Date(2026, 10, 10, 4, 0, 0, 0, loc)
	if !cycleA.Equal(expectedA) {
		t.Fatalf("GetCycleStartTime Case A failed: got %v, want %v", cycleA, expectedA)
	}

	// 场景 B: 当前时间 10月10日 02:00，刷新时间 04:00 -> 尚未到达今日 04:00，周期起始为 10月9日 04:00
	nowB := time.Date(2026, 10, 10, 2, 0, 0, 0, loc)
	cycleB := GetCycleStartTime("04:00", nowB)
	expectedB := time.Date(2026, 10, 9, 4, 0, 0, 0, loc)
	if !cycleB.Equal(expectedB) {
		t.Fatalf("GetCycleStartTime Case B failed: got %v, want %v", cycleB, expectedB)
	}

	// 3. 测试 IsTaskCompletedInCurrentCycle
	successTrue := true
	successFalse := false

	// 任务在 10月10日 04:30 成功运行过
	taskCompletedToday := &TaskConfig{
		RefreshTime:   "04:00",
		LastStartTime: "2026-10-10 04:30:00",
		LastSuccess:   &successTrue,
	}
	// 在 10月10日 05:00 判断，应为已完成
	if !IsTaskCompletedInCurrentCycle(taskCompletedToday, nowA) {
		t.Fatalf("taskCompletedToday should be completed at 05:00")
	}

	// 任务在昨天 10月9日 05:00 运行过，在今天 10月10日 05:00 判断，跨过了 04:00，应为未完成
	taskCompletedYesterday := &TaskConfig{
		RefreshTime:   "04:00",
		LastStartTime: "2026-10-09 05:00:00",
		LastSuccess:   &successTrue,
	}
	if IsTaskCompletedInCurrentCycle(taskCompletedYesterday, nowA) {
		t.Fatalf("taskCompletedYesterday should NOT be completed at 10月10日 05:00")
	}

	// 任务运行失败的情况，即使在今天也不能算作完成
	taskFailedToday := &TaskConfig{
		RefreshTime:   "04:00",
		LastStartTime: "2026-10-10 04:30:00",
		LastSuccess:   &successFalse,
	}
	if IsTaskCompletedInCurrentCycle(taskFailedToday, nowA) {
		t.Fatalf("taskFailedToday should NOT be completed")
	}

	// 4. 测试 GetWaitDurationUntilRefresh
	// 在 02:00 等待 04:00，应等待 2 小时
	waitDur := GetWaitDurationUntilRefresh("04:00", nowB)
	if waitDur != 2*time.Hour {
		t.Fatalf("wait duration should be 2h, got %v", waitDur)
	}

	// 在 05:00 等待 04:00，已到点，应为 0
	waitDurPassed := GetWaitDurationUntilRefresh("04:00", nowA)
	if waitDurPassed != 0 {
		t.Fatalf("wait duration passed should be 0, got %v", waitDurPassed)
	}
}

// TestTaskMaaEntryAliasesTransparency MXU 条目显示名映射的透传：Get 深拷贝隔离、UpdateTask 零值回退、落盘持久化
func TestTaskMaaEntryAliasesTransparency(t *testing.T) {
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	mgr, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	if err := mgr.AddTask(&TaskConfig{
		ID:              "alias_task",
		Name:            "制衣任务",
		Executable:      "cmd.exe",
		MaaEntryAliases: map[string]string{"q4vuql0": "制衣-上衣"},
	}); err != nil {
		t.Fatalf("AddTask failed: %v", err)
	}

	// 1. Get 返回的副本携带映射
	got := mgr.Get().Tasks[0]
	if got.MaaEntryAliases["q4vuql0"] != "制衣-上衣" {
		t.Fatalf("MaaEntryAliases should be passed through Get, got %+v", got.MaaEntryAliases)
	}

	// 2. 修改返回副本的映射不得波及 Manager 内部状态（Get 深拷贝）
	got.MaaEntryAliases["q4vuql0"] = "mutated"
	if v := mgr.Get().Tasks[0].MaaEntryAliases["q4vuql0"]; v != "制衣-上衣" {
		t.Fatalf("Mutating the returned copy must not affect manager state, got %q", v)
	}

	// 3. UpdateTask 未携带映射（nil）→ 回退旧值（既有"零值回退"模式）
	if err := mgr.UpdateTask(&TaskConfig{ID: "alias_task", Name: "改名后的制衣任务", Executable: "cmd.exe"}); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}
	if v := mgr.Get().Tasks[0].MaaEntryAliases["q4vuql0"]; v != "制衣-上衣" {
		t.Fatalf("Nil alias map on update should fall back to old value, got %q", v)
	}

	// 4. UpdateTask 携带新映射 → 覆盖
	if err := mgr.UpdateTask(&TaskConfig{ID: "alias_task", Executable: "cmd.exe", MaaEntryAliases: map[string]string{"vwd11s4": "制衣-下装"}}); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}
	aliases := mgr.Get().Tasks[0].MaaEntryAliases
	if len(aliases) != 1 || aliases["vwd11s4"] != "制衣-下装" {
		t.Fatalf("Explicit alias map should replace old one, got %+v", aliases)
	}

	// 5. 落盘持久化：重载后仍在
	reloaded, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if v := reloaded.Get().Tasks[0].MaaEntryAliases["vwd11s4"]; v != "制衣-下装" {
		t.Fatalf("Aliases should persist to config.json, got %+v", reloaded.Get().Tasks[0].MaaEntryAliases)
	}
}

func TestUpdateTaskPreservesMAABindings(t *testing.T) {
	tempDir := t.TempDir()
	// 创建 interface.json 模拟有效的 MAA 项目目录
	if err := os.WriteFile(filepath.Join(tempDir, "interface.json"), []byte(`{"name":"TestGame"}`), 0644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(filepath.Join(tempDir, "config.json"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	task := &TaskConfig{
		ID:            "test_task_1",
		Name:          "初始任务名",
		Executable:    filepath.Join(tempDir, "app.exe"),
		WorkingDir:    tempDir,
		MAAConfigID:   "profile_daily",
		MAAConfigName: "日常预设",
	}
	if err := mgr.AddTask(task); err != nil {
		t.Fatalf("AddTask failed: %v", err)
	}

	// 模拟前端编辑启动设置（只更新了名称与超时，未传递 MAAConfigID）
	updateReq := &TaskConfig{
		ID:             "test_task_1",
		Name:           "修改后的任务名",
		Executable:     filepath.Join(tempDir, "app.exe"),
		WorkingDir:     tempDir,
		TimeoutSeconds: 3600,
	}
	if err := mgr.UpdateTask(updateReq); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}

	updated := mgr.Get().Tasks[0]
	if updated.Name != "修改后的任务名" {
		t.Fatalf("Name not updated: %s", updated.Name)
	}
	if updated.MAAConfigID != "profile_daily" || updated.MAAConfigName != "日常预设" {
		t.Fatalf("Bug 3 regressed: MAA profile binding lost on task update! ID=%s, Name=%s", updated.MAAConfigID, updated.MAAConfigName)
	}
}

func TestUpdateTaskClearsMAABindingsWhenProgramChangedOrNonMAA(t *testing.T) {
	tempDir := t.TempDir()
	// 创建 interface.json 模拟有效的 MAA 项目目录
	if err := os.WriteFile(filepath.Join(tempDir, "interface.json"), []byte(`{"name":"TestGame"}`), 0644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(filepath.Join(tempDir, "config.json"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	task := &TaskConfig{
		ID:            "test_task_2",
		Name:          "MAA任务",
		Executable:    filepath.Join(tempDir, "app.exe"),
		WorkingDir:    tempDir,
		MAAConfigID:   "profile_daily",
		MAAConfigName: "日常预设",
	}
	if err := mgr.AddTask(task); err != nil {
		t.Fatalf("AddTask failed: %v", err)
	}

	// 场景 1: 用户修改了执行程序为普通程序（没有 interface.json）
	updateNonMAA := &TaskConfig{
		ID:          "test_task_2",
		Name:        "改为普通程序",
		Executable:  "cmd.exe",
		WorkingDir:  "",
		MAAConfigID: "profile_daily", // 前端可能残留或携带旧绑定
	}
	if err := mgr.UpdateTask(updateNonMAA); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}

	updated := mgr.Get().Tasks[0]
	if updated.MAAConfigID != "" || updated.MAAConfigName != "" {
		t.Fatalf("MAA bindings should be cleared for non-MAA executable! Got ID=%s, Name=%s", updated.MAAConfigID, updated.MAAConfigName)
	}
}

func TestUpdateTaskCanClearWorkingDirWhenChangingProgram(t *testing.T) {
	for _, changeProgram := range []bool{false, true} {
		tempDir := t.TempDir()
		configPath := filepath.Join(tempDir, "config.json")
		mgr, err := NewManager(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.AddTask(&TaskConfig{ID: "clear-dir", Executable: filepath.Join(tempDir, "old.exe"), WorkingDir: tempDir}); err != nil {
			t.Fatal(err)
		}
		executable := filepath.Join(tempDir, "old.exe")
		if changeProgram {
			executable = "cmd.exe"
		}
		if err := mgr.UpdateTask(&TaskConfig{ID: "clear-dir", Executable: executable, WorkingDir: ""}); err != nil {
			t.Fatal(err)
		}
		if got := mgr.Get().Tasks[0].WorkingDir; got != "" {
			t.Fatalf("WorkingDir should clear, got %q", got)
		}
		reloaded, err := NewManager(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := reloaded.Get().Tasks[0].WorkingDir; got != "" {
			t.Fatalf("persisted WorkingDir should clear, got %q", got)
		}
	}
}

func TestUpdateTaskMAABindingUsesEffectiveWorkingDir(t *testing.T) {
	tempDir := t.TempDir()
	makeProject := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "interface.json"), []byte(`{"name":"TestGame"}`), 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("empty directory equals executable directory", func(t *testing.T) {
		projectDir := filepath.Join(tempDir, "same")
		makeProject(projectDir)
		mgr, err := NewManager(filepath.Join(projectDir, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		executable := filepath.Join(projectDir, "app.exe")
		if err := mgr.AddTask(&TaskConfig{ID: "same", Executable: executable, WorkingDir: projectDir, MAAConfigID: "daily", MAAConfigName: "Daily"}); err != nil {
			t.Fatal(err)
		}
		if err := mgr.UpdateTask(&TaskConfig{ID: "same", Executable: executable, WorkingDir: ""}); err != nil {
			t.Fatal(err)
		}
		got := mgr.Get().Tasks[0]
		if got.WorkingDir != "" || got.MAAConfigID != "daily" {
			t.Fatalf("expected empty directory and retained binding, got %+v", got)
		}
	})

	t.Run("different MAA directory clears binding", func(t *testing.T) {
		programDir := filepath.Join(tempDir, "program")
		oldDir, newDir := filepath.Join(tempDir, "a"), filepath.Join(tempDir, "b")
		makeProject(oldDir)
		makeProject(newDir)
		mgr, err := NewManager(filepath.Join(tempDir, "other.json"))
		if err != nil {
			t.Fatal(err)
		}
		executable := filepath.Join(programDir, "app.exe")
		if err := mgr.AddTask(&TaskConfig{ID: "different", Executable: executable, WorkingDir: oldDir, MAAConfigID: "daily", MAAConfigName: "Daily"}); err != nil {
			t.Fatal(err)
		}
		if err := mgr.UpdateTask(&TaskConfig{ID: "different", Executable: executable, WorkingDir: newDir}); err != nil {
			t.Fatal(err)
		}
		got := mgr.Get().Tasks[0]
		if got.MAAConfigID != "" || got.MAAConfigName != "" {
			t.Fatalf("expected cleared binding after directory change, got %+v", got)
		}
	})
}

// TestUpdateSettingsRollbackOnSaveFailure 落盘失败时内存设置必须回滚，避免内存与文件不一致
func TestUpdateSettingsRollbackOnSaveFailure(t *testing.T) {
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	mgr, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// 先写入基线状态
	if err := mgr.UpdateAuthToken("old-pass-1"); err != nil {
		t.Fatalf("seed auth token failed: %v", err)
	}

	// 令配置文件只读，模拟落盘失败
	if err := os.Chmod(cfgPath, 0444); err != nil {
		t.Fatalf("Chmod failed: %v", err)
	}
	defer func() {
		if err := os.Chmod(cfgPath, 0644); err != nil {
			t.Fatalf("restore chmod failed: %v", err)
		}
	}()

	// 1. 访问密码：保存失败必须报错且内存回滚
	if err := mgr.UpdateAuthToken("new-pass-2"); err == nil {
		t.Fatal("Expected error when config file is read-only")
	}
	if got := mgr.Get().AuthToken; !VerifyAuthToken(got, "old-pass-1") {
		t.Fatalf("Expected auth token rollback to old-pass-1, got %q", got)
	}

	// 2. 局域网开关：同样回滚
	if err := mgr.UpdateLANEnabled(true); err == nil {
		t.Fatal("Expected error when config file is read-only")
	}
	if mgr.Get().LANEnabled {
		t.Fatal("Expected LANEnabled rollback to false")
	}

	// 3. 主题：同样回滚
	if err := mgr.UpdateTheme("light"); err == nil {
		t.Fatal("Expected error when config file is read-only")
	}
	if got := mgr.Get().Theme; got != "auto" {
		t.Fatalf("Expected theme rollback to auto, got %q", got)
	}

	// 恢复可写后重试成功，且落盘内容与新值一致
	if err := os.Chmod(cfgPath, 0644); err != nil {
		t.Fatalf("restore writable failed: %v", err)
	}
	if err := mgr.UpdateAuthToken("new-pass-2"); err != nil {
		t.Fatalf("retry after chmod failed: %v", err)
	}
	reloaded, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if got := reloaded.Get().AuthToken; !IsHashedAuthToken(got) || !VerifyAuthToken(got, "new-pass-2") {
		t.Fatalf("Expected persisted hashed token for new-pass-2, got %q", got)
	}
}
