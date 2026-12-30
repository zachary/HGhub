package hpp

import (
	"fmt"
	"slices"
)

func formsSupports(method string) bool {
	return slices.Contains([]string{
		"auth.getMethods", "auth.submit", "auth.getProfile", "auth.logout", "ui.getActions", "ui.submit",
	}, method)
}

func badForm(path, message string) *PluginError {
	return Internal(fmt.Sprintf("%s: %s", path, message))
}

func objectAt(v any, path string, keys ...string) (map[string]any, error) {
	o := toMap(v)
	if o == nil {
		return nil, badForm(path, "必须为对象")
	}
	keepKeys(o, keys...)
	return o, nil
}

func formString(o map[string]any, key, path string) (string, error) {
	s, ok := o[key].(string)
	if !ok {
		return "", badForm(path+"."+key, "必须为文本")
	}
	return s, nil
}

func formIdentifier(o map[string]any, key, path string) (string, error) {
	s, err := formString(o, key, path)
	if err != nil {
		return "", err
	}
	if s == "" || len(s) > 256 {
		return "", badForm(path+"."+key, "标识必须为 1–256 字节")
	}
	return s, nil
}

func formText(o map[string]any, key string, max int, path string, warnings *[]string) error {
	if _, ok := o[key]; !ok {
		return nil
	}
	s, err := formString(o, key, path)
	if err != nil {
		return err
	}
	if runeLen(s) > max {
		*warnings = append(*warnings, fmt.Sprintf("%s.%s: 展示文本已截断", path, key))
	}
	o[key] = takeRunes(s, max)
	return nil
}

func formImage(o map[string]any, key string, http bool, path string, warnings *[]string) error {
	v, ok := o[key]
	if !ok {
		return nil
	}
	res, err := validateResource(v, http)
	if err != nil {
		return badForm(path+"."+key, "资源引用无效")
	}
	o[key] = res
	return nil
}

func validateProfile(v any, http bool, path string, warnings *[]string) (any, error) {
	o, err := objectAt(v, path, "id", "name", "avatar", "description", "stats")
	if err != nil {
		return nil, err
	}
	if _, err := formIdentifier(o, "id", path); err != nil {
		return nil, err
	}
	name, err := formString(o, "name", path)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, badForm(path+".name", "不得为空")
	}
	_ = formText(o, "name", 200, path, warnings)
	_ = formText(o, "description", 5000, path, warnings)
	_ = formImage(o, "avatar", http, path, warnings)
	if statsRaw, ok := o["stats"]; ok {
		stats := toMap(statsRaw)
		if stats == nil {
			return nil, badForm(path+".stats", "必须为计数对象")
		}
		for _, sv := range stats {
			if !isNonNegativeInt(sv) {
				return nil, badForm(path+".stats", "计数必须为非负整数")
			}
		}
	}
	return o, nil
}

func validateFormValue(v any, http bool, path string, warnings *[]string) (any, error) {
	o, err := objectAt(v, path, "title", "description", "fields", "submitLabel")
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"title", "submitLabel", "description"} {
		max := 200
		if k == "description" {
			max = 5000
		}
		_ = formText(o, k, max, path, warnings)
	}
	fieldsRaw, ok := toSlice(o["fields"])
	if !ok {
		return nil, badForm(path+".fields", "必须为数组")
	}
	delete(o, "fields")
	keys := map[string]bool{}
	out := make([]any, 0, len(fieldsRaw))
	for i, fieldRaw := range fieldsRaw {
		p := fmt.Sprintf("%s.fields[%d]", path, i)
		f, err := objectAt(fieldRaw, p, "key", "type", "label", "placeholder", "required", "value", "options", "image")
		if err != nil {
			return nil, err
		}
		key, err := formIdentifier(f, "key", p)
		if err != nil {
			return nil, err
		}
		if keys[key] {
			return nil, badForm(p+".key", "字段重复")
		}
		keys[key] = true
		kind, err := formString(f, "type", p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains([]string{"text", "password", "email", "number", "otp", "select", "hidden", "captcha"}, kind) {
			return nil, badForm(p+".type", "未知字段类型")
		}
		for _, k := range []string{"label", "placeholder"} {
			_ = formText(f, k, 200, p, warnings)
		}
		if _, ok := f["value"]; ok {
			if _, err := formString(f, "value", p); err != nil {
				return nil, err
			}
		}
		if req, ok := f["required"]; ok {
			if _, ok := req.(bool); !ok {
				return nil, badForm(p+".required", "必须为布尔值")
			}
		}
		_ = formImage(f, "image", http, p, warnings)
		if _, hasOptions := f["options"]; kind == "select" || hasOptions {
			options, ok := toSlice(f["options"])
			if !ok {
				return nil, badForm(p+".options", "必须为数组")
			}
			delete(f, "options")
			values := map[string]bool{}
			clean := make([]any, 0, len(options))
			for j, optionRaw := range options {
				q := fmt.Sprintf("%s.options[%d]", p, j)
				opt, err := objectAt(optionRaw, q, "value", "label")
				if err != nil {
					return nil, err
				}
				val, err := formString(opt, "value", q)
				if err != nil {
					return nil, err
				}
				if values[val] {
					return nil, badForm(q+".value", "选项重复")
				}
				values[val] = true
				if _, err := formString(opt, "label", q); err != nil {
					return nil, err
				}
				_ = formText(opt, "label", 200, q, warnings)
				clean = append(clean, opt)
			}
			f["options"] = clean
		}
		out = append(out, f)
	}
	o["fields"] = out
	return o, nil
}

func validateDescriptors(v any, auth, http bool, path string, warnings *[]string) (any, error) {
	a, ok := toSlice(v)
	if !ok {
		return nil, badForm(path, "必须为数组")
	}
	out := make([]any, 0, min(len(a), 100))
	ids := map[string]bool{}
	if len(a) > 100 {
		*warnings = append(*warnings, fmt.Sprintf("%s: 超量条目已丢弃", path))
	}
	for i, item := range a {
		if i >= 100 {
			break
		}
		p := fmt.Sprintf("%s[%d]", path, i)
		result, err := func() (any, error) {
			keys := []string{"id", "label", "form"}
			if !auth {
				keys = []string{"id", "label", "description", "form"}
			}
			d, err := objectAt(item, p, keys...)
			if err != nil {
				return nil, err
			}
			id, err := formIdentifier(d, "id", p)
			if err != nil {
				return nil, err
			}
			if _, err := formString(d, "label", p); err != nil {
				return nil, err
			}
			_ = formText(d, "label", 200, p, warnings)
			_ = formText(d, "description", 5000, p, warnings)
			if !auth {
				if _, ok := d["form"]; true {
					_ = ok
				}
			}
			if !auth || d["form"] != nil {
				formRaw := d["form"]
				delete(d, "form")
				f, err := validateFormValue(formRaw, http, p+".form", warnings)
				if err != nil {
					return nil, err
				}
				d["form"] = f
			}
			if ids[id] {
				return nil, badForm(p+".id", "条目标识重复")
			}
			ids[id] = true
			return d, nil
		}()
		if err != nil {
			pe := AsPluginError(err)
			*warnings = append(*warnings, pe.Message)
			continue
		}
		out = append(out, result)
	}
	return out, nil
}

func validateFormResult(method string, v any, http bool, warnings *[]string) (any, error) {
	switch method {
	case "auth.getMethods":
		o, err := objectAt(v, method, "methods", "registerUrl")
		if err != nil {
			return nil, err
		}
		methods, err := validateDescriptors(o["methods"], true, http, "auth.getMethods.methods", warnings)
		delete(o, "methods")
		if err != nil {
			return nil, err
		}
		o["methods"] = methods
		if _, ok := o["registerUrl"]; ok {
			raw, err := formString(o, "registerUrl", method)
			if err == nil {
				if err := ValidateURL(raw, true, false); err != nil {
					return nil, badForm("auth.getMethods.registerUrl", "必须为 HTTP(S) 地址")
				}
			} else {
				return nil, badForm("auth.getMethods.registerUrl", "必须为 HTTP(S) 地址")
			}
		}
		return o, nil
	case "ui.getActions":
		return validateDescriptors(v, false, http, method, warnings)
	case "auth.getProfile":
		if v == nil {
			return nil, nil
		}
		return validateProfile(v, http, method, warnings)
	case "auth.logout":
		if v == nil {
			return nil, nil
		}
		return nil, badForm(method, "必须无返回值")
	case "auth.submit", "ui.submit":
		o, err := objectAt(v, method, "status", "form", "user", "message")
		if err != nil {
			return nil, err
		}
		status, err := formString(o, "status", method)
		if err != nil {
			return nil, err
		}
		switch status {
		case "next":
			formRaw := o["form"]
			delete(o, "form")
			f, err := validateFormValue(formRaw, http, method+".form", warnings)
			if err != nil {
				return nil, err
			}
			keepKeys(o, "status")
			o["form"] = f
		case "ok":
			if method == "auth.submit" {
				userRaw := o["user"]
				delete(o, "user")
				user, err := validateProfile(userRaw, http, "auth.submit.user", warnings)
				if err != nil {
					return nil, err
				}
				keepKeys(o, "status")
				o["user"] = user
			} else {
				keepKeys(o, "status", "message")
				_ = formText(o, "message", 5000, method, warnings)
			}
		default:
			return nil, badForm(method+".status", "必须为 ok 或 next")
		}
		return o, nil
	default:
		return nil, NewError("UNSUPPORTED", "未知表单方法")
	}
}

func validateFormParams(method string, params any) error {
	if !formsSupports(method) {
		return nil
	}
	o := toMap(params)
	if o == nil {
		return Invalid("表单参数必须为对象")
	}
	if method == "auth.submit" || method == "ui.submit" {
		key := "actionId"
		if method == "auth.submit" {
			key = "methodId"
		}
		if _, err := formIdentifier(o, key, method); err != nil {
			return Invalid(key + " 无效")
		}
		values := toMap(o["values"])
		if values == nil {
			return Invalid("values 必须为字符串键值对象")
		}
		for _, v := range values {
			if _, ok := v.(string); !ok {
				return Invalid("values 必须为字符串键值对象")
			}
		}
	}
	return nil
}
