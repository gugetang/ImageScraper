package main

import (
	"strings"
	"testing"
)

// 刷新页面后 selectedTaskId 为空，若已有任务正在采集，主按钮必须直接
// 显示「暂停采集」，不能只显示默认页的「开始采集」让用户找不到暂停。
func TestInitialLoadSelectsActiveTaskForPauseButton(t *testing.T) {
	for _, want := range []string{
		"let initialTaskSelectionDone=false",
		"const act=tasks.find(x=>x.status==='running'||x.status==='queued'||x.status==='paused')",
		"if(!initialTaskSelectionDone){initialTaskSelectionDone=true;",
		"if(!selectedTaskId&&act){saveActivePage();selectedTaskId=act.id;editingTaskId=null;",
		"pauseBtn.textContent=running?'暂停采集':'开始采集'",
	} {
		if !strings.Contains(uiHTML, want) {
			t.Fatalf("ui.html 缺少刷新后恢复暂停按钮逻辑: %s", want)
		}
	}
}

// 关闭运行中任务时后端要等 worker 退出，前端必须立即显示关闭中并防重复点击，
// 不能让 × 看起来没反应。
func TestCloseTabShowsClosingState(t *testing.T) {
	for _, want := range []string{
		"let closingTabs=new Set()",
		"if(closingTabs.has(id))return;",
		"closingTabs.add(id);toast('正在关闭任务标签…');loadTasks();",
		"${closingTabs.has(t.id)?' 关闭中':''}",
		"${closingTabs.has(t.id)?'…':'×'}",
		"finally{closingTabs.delete(id);loadTasks();loadFiles()}",
	} {
		if !strings.Contains(uiHTML, want) {
			t.Fatalf("ui.html 缺少关闭标签反馈逻辑: %s", want)
		}
	}
}
