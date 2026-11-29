package scenarios

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type Scenario struct {
	APIVersion string   `yaml:"apiVersion" json:"apiVersion"`
	Kind       string   `yaml:"kind" json:"kind"`
	Metadata   Metadata `yaml:"metadata" json:"metadata"`
	Spec       Spec     `yaml:"spec" json:"spec"`
}

type Metadata struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description" json:"description"`
}

type Spec struct {
	Namespace string  `yaml:"namespace" json:"namespace"`
	Selector  string  `yaml:"selector" json:"selector"`
	Stages    []Stage `yaml:"stages" json:"stages"`
}

type Stage struct {
	Name     string         `yaml:"name" json:"name"`
	Action   string         `yaml:"action" json:"action"`     // netem | podkill | wait | recover
	Duration string         `yaml:"duration" json:"duration"` // "30s"，字符串！
	Params   map[string]any `yaml:"params" json:"params"`
}

// Load 读取并校验场景文件
func Load(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取场景文件失败: %w", err)
	}
	var s Scenario
	if err := yaml.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("解析 YAML 失败: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

func (s *Scenario) Validate() error {
	if s.Spec.Namespace == "" {
		return fmt.Errorf("spec.namespace 不能为空")
	}
	if s.Spec.Selector == "" {
		return fmt.Errorf("spec.selector 不能为空")
	}
	if len(s.Spec.Stages) == 0 {
		return fmt.Errorf("spec.stages 不能为空")
	}
	for i, st := range s.Spec.Stages {
		if st.Action == "" {
			return fmt.Errorf("stages[%d] 缺少 action", i)
		}
		if !isKnownAction(st.Action) {
			return fmt.Errorf("stages[%d].action=%q 不支持（可选: netem/podkill/wait/recover）", i, st.Action)
		}
		if st.Duration != "" {
			if _, err := time.ParseDuration(st.Duration); err != nil {
				return fmt.Errorf("stages[%d].duration=%q 非法: %w", i, st.Duration, err)
			}
		}
	}
	return nil
}
