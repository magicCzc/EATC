package store

import (
	"testing"
	"testing/fstest"
)

// TestParseMigrationName 验证迁移文件名解析。
//
// 用例说明：
//
//	正常格式、缺少下划线、序号非数字、序号为零四种情况。
func TestParseMigrationName(t *testing.T) {
	cases := []struct {
		name        string
		file        string
		wantVersion int
		wantName    string
		wantErr     bool
	}{
		{
			name:        "标准格式",
			file:        "0001_org_core.sql",
			wantVersion: 1,
			wantName:    "org_core",
		},
		{
			name:        "多位序号",
			file:        "0012_usage_cost.sql",
			wantVersion: 12,
			wantName:    "usage_cost",
		},
		{
			name:    "缺少下划线",
			file:    "0001.sql",
			wantErr: true,
		},
		{
			name:    "序号非数字",
			file:    "abcd_org_core.sql",
			wantErr: true,
		},
		{
			name:    "序号为零",
			file:    "0000_zero.sql",
			wantErr: true,
		},
		{
			name:    "下划线在末尾",
			file:    "0001_.sql",
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			version, migName, err := parseMigrationName(c.file)
			if c.wantErr {
				if err == nil {
					t.Fatalf("应报错但未报错: %s", c.file)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if version != c.wantVersion {
				t.Fatalf("序号应为 %d, got=%d", c.wantVersion, version)
			}
			if migName != c.wantName {
				t.Fatalf("描述应为 %s, got=%s", c.wantName, migName)
			}
		})
	}
}

// TestNewMigratorDuplicateVersion 验证序号重复会被拒绝。
//
// 原因：序号重复会让执行顺序失去确定性，必须在启动时就报错。
func TestNewMigratorDuplicateVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"0001_a.sql": {Data: []byte("SELECT 1")},
		"0001_b.sql": {Data: []byte("SELECT 2")},
	}
	if _, err := NewMigrator(nil, fsys); err == nil {
		t.Fatalf("序号重复时应报错")
	}
}

// TestNewMigratorSortedByVersion 验证迁移按序号升序加载。
func TestNewMigratorSortedByVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_second.sql": {Data: []byte("SELECT 2")},
		"0001_first.sql":  {Data: []byte("SELECT 1")},
		"0010_tenth.sql":  {Data: []byte("SELECT 10")},
	}
	m, err := NewMigrator(nil, fsys)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	list := m.Migrations()
	if len(list) != 3 {
		t.Fatalf("应有 3 条迁移, got=%d", len(list))
	}
	wantVersions := []int{1, 2, 10}
	for i, want := range wantVersions {
		if list[i].Version != want {
			t.Fatalf("第 %d 条序号应为 %d, got=%d", i, want, list[i].Version)
		}
	}
}

// TestChecksumStable 验证校验和稳定且对内容敏感。
//
// 用途：校验和用于检测历史迁移被改动，误报会导致服务起不来。
func TestChecksumStable(t *testing.T) {
	a := checksum([]byte("SELECT 1"))
	b := checksum([]byte("SELECT 1"))
	c := checksum([]byte("SELECT 2"))
	if a != b {
		t.Fatalf("相同内容校验和应一致")
	}
	if a == c {
		t.Fatalf("不同内容校验和应不同")
	}
	if len(a) != 64 {
		t.Fatalf("SHA-256 十六进制长度应为 64, got=%d", len(a))
	}
}
