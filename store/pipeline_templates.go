package store

import (
	"encoding/json"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
)

const pipelineTemplateColumns = `id, name, description, icon, nodes, edges, created_at, updated_at`

func scanPipelineTemplate(row scanner) (*models.PipelineTemplate, error) {
	var t models.PipelineTemplate
	var nodes, edges []byte
	if err := row.Scan(&t.ID, &t.Name, &t.Description, &t.Icon, &nodes, &edges, dbTime{&t.CreatedAt}, dbTime{&t.UpdatedAt}); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(nodes, &t.Nodes); err != nil {
		return nil, fmt.Errorf("decode nodes: %w", err)
	}
	if err := json.Unmarshal(edges, &t.Edges); err != nil {
		return nil, fmt.Errorf("decode edges: %w", err)
	}
	return &t, nil
}

func marshalTemplateGraph(t *models.PipelineTemplate) (nodes, edges string, err error) {
	n, err := json.Marshal(t.Nodes)
	if err != nil {
		return "", "", fmt.Errorf("marshal nodes: %w", err)
	}
	e, err := json.Marshal(t.Edges)
	if err != nil {
		return "", "", fmt.Errorf("marshal edges: %w", err)
	}
	return string(n), string(e), nil
}

func (s sqlStore) CreatePipelineTemplate(t *models.PipelineTemplate) error {
	nodes, edges, err := marshalTemplateGraph(t)
	if err == nil {
		_, err = s.exec(`INSERT INTO pipeline_templates (`+pipelineTemplateColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, t.Name, t.Description, t.Icon, nodes, edges, s.at(t.CreatedAt), s.at(t.UpdatedAt))
	}
	return wrapStoreErr("CreatePipelineTemplate", t.ID, err)
}

func (s sqlStore) GetPipelineTemplate(id string) (*models.PipelineTemplate, error) {
	t, err := scanPipelineTemplate(s.queryRow(`SELECT `+pipelineTemplateColumns+` FROM pipeline_templates WHERE id = ?`, id))
	return t, wrapStoreErr("GetPipelineTemplate", id, err)
}

func (s sqlStore) ListPipelineTemplates() ([]models.PipelineTemplate, error) {
	templates, err := collect(s, scanPipelineTemplate, `SELECT `+pipelineTemplateColumns+` FROM pipeline_templates ORDER BY created_at`)
	return templates, wrapStoreErr("ListPipelineTemplates", "", err)
}

func (s sqlStore) UpdatePipelineTemplate(t *models.PipelineTemplate) error {
	nodes, edges, err := marshalTemplateGraph(t)
	if err != nil {
		return wrapStoreErr("UpdatePipelineTemplate", t.ID, err)
	}
	return s.change("template", t.ID, `UPDATE pipeline_templates
		SET name = ?, description = ?, icon = ?, nodes = ?, edges = ?, updated_at = ? WHERE id = ?`,
		t.Name, t.Description, t.Icon, nodes, edges, s.at(t.UpdatedAt), t.ID)
}

func (s sqlStore) DeletePipelineTemplate(id string) error {
	return s.change("template", id, `DELETE FROM pipeline_templates WHERE id = ?`, id)
}

// seedPipelineTemplates offers this database the built-in templates it was
// not offered before (seedBuiltinTemplates).
func (s sqlStore) seedPipelineTemplates() error {
	return seedBuiltinTemplates(s.GetSetting, s.SetSetting, s.ListPipelineTemplates, s.CreatePipelineTemplate)
}
