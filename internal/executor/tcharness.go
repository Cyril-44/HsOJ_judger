package executor

import (
	"fmt"
	"regexp"
	"strings"
)

// tcSignature is the parsed solution method signature (C++ notation).
type tcSignature struct {
	ReturnType tcType
	Method     string
	Params     []tcParam
}

type tcParam struct {
	Type tcType
	Name string
}

// tcType is one TopCoder value type: a base scalar, optionally an array.
type tcType struct {
	Base  string // int | long | bool | double | string
	Array bool
}

var tcBaseTypes = map[string]string{
	"int": "int", "long long": "long", "long": "long", "int64_t": "long",
	"bool": "bool", "double": "double", "string": "string",
	"vector<int>": "int", "vector<long long>": "long", "vector<int64_t>": "long",
	"vector<bool>": "bool", "vector<double>": "double", "vector<string>": "string",
}

var signaturePattern = regexp.MustCompile(`^\s*([A-Za-z_][\w\s]*?)\s+([A-Za-z_]\w*)\s*\((.*)\)\s*$`)
var paramSplitPattern = regexp.MustCompile(`\s+`)

// parseTcSignature parses "int findSubset(vector<int> numbers)".
func parseTcSignature(signature string) (*tcSignature, error) {
	match := signaturePattern.FindStringSubmatch(signature)
	if match == nil {
		return nil, fmt.Errorf("cannot parse grader_signature %q", signature)
	}
	returnType := strings.TrimSpace(match[1])
	base, ok := tcBaseTypes[returnType]
	if !ok {
		return nil, fmt.Errorf("unsupported return type %q in grader_signature", returnType)
	}
	parsed := &tcSignature{Method: match[2], ReturnType: tcType{Base: base, Array: strings.HasPrefix(returnType, "vector<")}}
	argumentList := strings.TrimSpace(match[3])
	if argumentList == "" {
		return parsed, nil
	}
	for _, raw := range tcSplitTop(argumentList) {
		parts := paramSplitPattern.Split(strings.TrimSpace(raw), -1)
		if len(parts) < 2 {
			return nil, fmt.Errorf("cannot parse parameter %q in grader_signature", raw)
		}
		declaration := strings.Join(parts[:len(parts)-1], " ")
		base, ok := tcBaseTypes[declaration]
		if !ok {
			return nil, fmt.Errorf("unsupported parameter type %q in grader_signature", declaration)
		}
		parsed.Params = append(parsed.Params, tcParam{
			Type: tcType{Base: base, Array: strings.HasPrefix(declaration, "vector<")},
			Name: parts[len(parts)-1],
		})
	}
	return parsed, nil
}

// tcSplitTop splits on top-level commas, honoring <...> nesting and quotes.
func tcSplitTop(value string) []string {
	var out []string
	var current strings.Builder
	depth, inString := 0, false
	for _, ch := range value {
		switch {
		case inString:
			current.WriteRune(ch)
			if ch == '"' {
				inString = false
			}
		case ch == '"':
			current.WriteRune(ch)
			inString = true
		case ch == '<' || ch == '(':
			depth++
			current.WriteRune(ch)
		case ch == '>' || ch == ')':
			depth--
			current.WriteRune(ch)
		case ch == ',' && depth == 0:
			out = append(out, strings.TrimSpace(current.String()))
			current.Reset()
		default:
			current.WriteRune(ch)
		}
	}
	if trimmed := strings.TrimSpace(current.String()); trimmed != "" {
		out = append(out, trimmed)
	}
	return out
}

var (
	cppClassNamePattern  = regexp.MustCompile(`(?m)^\s*class\s+([A-Za-z_]\w*)`)
	javaClassNamePattern = regexp.MustCompile(`(?m)^\s*(?:public\s+)?class\s+([A-Za-z_]\w*)`)
	pascalUnitPattern    = regexp.MustCompile(`(?mi)^\s*unit\s+([A-Za-z_]\w*)\s*;`)
	javaPublicClass      = regexp.MustCompile(`(?m)^\s*public\s+class\s+([A-Za-z_]\w*)`)
)

// tcCppMain generates the C++ driver: TopCoder-notation arguments arrive one
// per line on stdin, the solution method runs, and the return value prints as
// one TopCoder-notation line.
func tcCppMain(className string, signature *tcSignature) string {
	var b strings.Builder
	b.WriteString(`#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <iostream>
#include <sstream>
#include <string>
#include <vector>

using namespace std;

namespace tcio {
static string trim(const string& s) {
    size_t a = s.find_first_not_of(" \t\r\n");
    if (a == string::npos) return "";
    size_t b = s.find_last_not_of(" \t\r\n");
    return s.substr(a, b - a + 1);
}

// Splits one TopCoder-notation line into top-level tokens: braces are
// dropped, quoted commas stay inside their token, quotes are preserved.
static vector<string> split(const string& line) {
    vector<string> out;
    string cur;
    bool inString = false, touched = false;
    for (char ch : line) {
        if (inString) {
            cur += ch;
            if (ch == '"') inString = false;
            continue;
        }
        if (ch == '"') { cur += ch; inString = true; touched = true; continue; }
        if (ch == '{' || ch == '[' || ch == '}' || ch == ']') continue;
        if (ch == ',') {
            out.push_back(trim(cur));
            cur.clear(); touched = false;
            continue;
        }
        if (ch == ' ' || ch == '\t' || ch == '\r') continue;
        cur += ch; touched = true;
    }
    if (!cur.empty() || touched) out.push_back(trim(cur));
    return out;
}

static string stripQuotes(const string& s) {
    if (s.size() >= 2 && s.front() == '"' && s.back() == '"') return s.substr(1, s.size() - 2);
    return s;
}
static int toInt(const string& s) { return atoi(trim(s).c_str()); }
static long long toLong(const string& s) { return atoll(trim(s).c_str()); }
static double toDouble(const string& s) { return atof(trim(s).c_str()); }
static bool toBool(const string& s) { return trim(s) == "true"; }
static string readLine() {
    string line;
    if (!getline(cin, line)) line.clear();
    return line;
}
static vector<int> readIntArray() {
    auto t = split(readLine());
    vector<int> v; v.reserve(t.size());
    for (auto& item : t) v.push_back(toInt(item));
    return v;
}
static vector<long long> readLongArray() {
    auto t = split(readLine());
    vector<long long> v; v.reserve(t.size());
    for (auto& item : t) v.push_back(toLong(item));
    return v;
}
static vector<double> readDoubleArray() {
    auto t = split(readLine());
    vector<double> v; v.reserve(t.size());
    for (auto& item : t) v.push_back(toDouble(item));
    return v;
}
static vector<bool> readBoolArray() {
    auto t = split(readLine());
    vector<bool> v; v.reserve(t.size());
    for (auto& item : t) v.push_back(toBool(item));
    return v;
}
static vector<string> readStringArray() {
    auto t = split(readLine());
    vector<string> v; v.reserve(t.size());
    for (auto& item : t) v.push_back(stripQuotes(item));
    return v;
}
static string formatDouble(double value) {
    char buffer[64];
    snprintf(buffer, sizeof(buffer), "%.6f", value);
    return buffer;
}
} // namespace tcio

#include "tc_user_source.inc"

int main() {
`)
	for i, param := range signature.Params {
		// tcCppReadExpr emits the full "type name = reader;" declaration.
		b.WriteString("\t" + tcCppReadExpr(param.Type, i) + "\n")
	}
	b.WriteString("\t" + className + " sol;\n")
	args := make([]string, len(signature.Params))
	for i := range signature.Params {
		args[i] = fmt.Sprintf("p%d", i)
	}
	b.WriteString("\t")
	switch {
	case signature.ReturnType.Base == "string" && !signature.ReturnType.Array:
		b.WriteString("string tcResult = ")
	case signature.ReturnType.Array:
		b.WriteString("auto tcResult = ")
	default:
		b.WriteString("auto tcResult = ")
	}
	b.WriteString("sol." + signature.Method + "(" + strings.Join(args, ", ") + ");\n")
	b.WriteString("\tstring tcOut;\n")
	b.WriteString(tcCppFormatExpr(signature.ReturnType, "tcResult"))
	b.WriteString("\tcout << tcOut << endl;\n\treturn 0;\n}\n")
	return b.String()
}

func tcCppParamDecl(t tcType) string {
	switch {
	case t.Array && t.Base == "int":
		return "vector<int> p"
	case t.Array && t.Base == "long":
		return "vector<long long> p"
	case t.Array && t.Base == "double":
		return "vector<double> p"
	case t.Array && t.Base == "bool":
		return "vector<bool> p"
	case t.Array && t.Base == "string":
		return "vector<string> p"
	case t.Base == "int":
		return "int p"
	case t.Base == "long":
		return "long long p"
	case t.Base == "double":
		return "double p"
	case t.Base == "bool":
		return "bool p"
	default:
		return "string p"
	}
}

func tcCppParamDeclFor(t tcType, index int) string {
	return tcCppParamDecl(t) + fmt.Sprint(index)
}

func tcCppReadExpr(t tcType, index int) string {
	decl := tcCppParamDeclFor(t, index)
	var reader string
	switch {
	case t.Array && t.Base == "int":
		reader = "tcio::readIntArray()"
	case t.Array && t.Base == "long":
		reader = "tcio::readLongArray()"
	case t.Array && t.Base == "double":
		reader = "tcio::readDoubleArray()"
	case t.Array && t.Base == "bool":
		reader = "tcio::readBoolArray()"
	case t.Array:
		reader = "tcio::readStringArray()"
	case t.Base == "int":
		reader = "tcio::toInt(tcio::readLine())"
	case t.Base == "long":
		reader = "tcio::toLong(tcio::readLine())"
	case t.Base == "double":
		reader = "tcio::toDouble(tcio::readLine())"
	case t.Base == "bool":
		reader = "tcio::toBool(tcio::readLine())"
	default:
		reader = "tcio::stripQuotes(tcio::readLine())"
	}
	return decl + " = " + reader + ";"
}

func tcCppFormatExpr(t tcType, value string) string {
	switch {
	case t.Array:
		base := t.Base
		return fmt.Sprintf(`{
    ostringstream tcStream;
    tcStream << "{";
    for (size_t tcI = 0; tcI < %[1]s.size(); ++tcI) {
        if (tcI) tcStream << ",";
        tcStream << %[2]s;
    }
    tcStream << "}";
    tcOut = tcStream.str();
}
`, value, tcCppScalarExpr(base, value+"[tcI]"))
	case t.Base == "string":
		return fmt.Sprintf("\ttcOut = string(\"\\\"\") + %s + \"\\\"\";\n", value)
	case t.Base == "double":
		return fmt.Sprintf("\ttcOut = tcio::formatDouble(%s);\n", value)
	case t.Base == "bool":
		return fmt.Sprintf("\ttcOut = %s ? \"true\" : \"false\";\n", value)
	default:
		return fmt.Sprintf("\ttcOut = to_string(%s);\n", value)
	}
}

func tcCppScalarExpr(base, value string) string {
	switch base {
	case "string":
		return "(\"\\\"\" + " + value + " + \"\\\"\")"
	case "bool":
		return "(" + value + " ? \"true\" : \"false\")"
	case "double":
		return "tcio::formatDouble(" + value + ")"
	default:
		return "to_string(" + value + ")"
	}
}

// tcJavaRunner generates a TCRunner class that reads the parameters from
// stdin (one TopCoder-notation line each), invokes the solution method, and
// prints the result as one TopCoder-notation line.
func tcJavaRunner(className string, signature *tcSignature) string {
	var b strings.Builder
	b.WriteString(`import java.io.*;
import java.util.*;

public class TCRunner {
    static BufferedReader in = new BufferedReader(new InputStreamReader(System.in));

    static String readLine() throws IOException {
        String line = in.readLine();
        return line == null ? "" : line.trim();
    }

    static String stripQuotes(String s) {
        if (s.length() >= 2 && s.charAt(0) == '"' && s.charAt(s.length() - 1) == '"') {
            return s.substring(1, s.length() - 1);
        }
        return s;
    }

    // Splits one TopCoder-notation line into top-level tokens; quoted commas
    // stay inside their token and quotes are preserved.
    static java.util.List<String> split(String line) {
        java.util.List<String> out = new ArrayList<>();
        StringBuilder cur = new StringBuilder();
        boolean inString = false, touched = false;
        for (char ch : line.toCharArray()) {
            if (inString) {
                cur.append(ch);
                if (ch == '"') inString = false;
                continue;
            }
            if (ch == '"') { cur.append(ch); inString = true; touched = true; continue; }
            if (ch == '{' || ch == '[' || ch == '}' || ch == ']') continue;
            if (ch == ',') { out.add(cur.toString().trim()); cur.setLength(0); touched = false; continue; }
            if (ch == ' ' || ch == '\t' || ch == '\r') continue;
            cur.append(ch); touched = true;
        }
        if (cur.length() > 0 || touched) out.add(cur.toString().trim());
        return out;
    }

    static String[] tokens(String line) {
        java.util.List<String> list = split(line);
        return list.toArray(new String[0]);
    }

    static int[] readIntArray() throws IOException { return readIntArray(readLine()); }
    static int[] readIntArray(String line) {
        String[] t = tokens(line);
        int[] v = new int[t.length];
        for (int i = 0; i < t.length; i++) v[i] = Integer.parseInt(t[i].trim());
        return v;
    }
    static long[] readLongArray() throws IOException { return readLongArray(readLine()); }
    static long[] readLongArray(String line) {
        String[] t = tokens(line);
        long[] v = new long[t.length];
        for (int i = 0; i < t.length; i++) v[i] = Long.parseLong(t[i].trim());
        return v;
    }
    static double[] readDoubleArray() throws IOException { return readDoubleArray(readLine()); }
    static double[] readDoubleArray(String line) {
        String[] t = tokens(line);
        double[] v = new double[t.length];
        for (int i = 0; i < t.length; i++) v[i] = Double.parseDouble(t[i].trim());
        return v;
    }
    static boolean[] readBoolArray() throws IOException { return readBoolArray(readLine()); }
    static boolean[] readBoolArray(String line) {
        String[] t = tokens(line);
        boolean[] v = new boolean[t.length];
        for (int i = 0; i < t.length; i++) v[i] = t[i].trim().equals("true");
        return v;
    }
    static String[] readStringArray() throws IOException { return readStringArray(readLine()); }
    static String[] readStringArray(String line) {
        String[] t = tokens(line);
        for (int i = 0; i < t.length; i++) t[i] = stripQuotes(t[i]);
        return t;
    }

    static String formatArray(String[] parts) {
        StringBuilder out = new StringBuilder("{");
        for (int i = 0; i < parts.length; i++) {
            if (i > 0) out.append(",");
            out.append(parts[i]);
        }
        return out.append("}").toString();
    }

    public static void main(String[] args) throws IOException {
`)
	b.WriteString("        " + className + " sol = new " + className + "();\n")
	for i, param := range signature.Params {
		b.WriteString("        " + tcJavaType(param.Type) + " p" + fmt.Sprint(i) + " = " + tcJavaReadExpr(param.Type) + ";\n")
	}
	callArgs := make([]string, len(signature.Params))
	for i := range signature.Params {
		callArgs[i] = "p" + fmt.Sprint(i)
	}
	call := "sol." + signature.Method + "(" + strings.Join(callArgs, ", ") + ")"
	switch {
	case signature.ReturnType.Array && signature.ReturnType.Base == "int":
		b.WriteString("        int[] tcR = " + call + ";\n")
		b.WriteString("        String[] tcParts = new String[tcR.length];\n        for (int i = 0; i < tcR.length; i++) tcParts[i] = String.valueOf(tcR[i]);\n")
		b.WriteString("        System.out.println(formatArray(tcParts));\n")
	case signature.ReturnType.Array && signature.ReturnType.Base == "long":
		b.WriteString("        long[] tcR = " + call + ";\n")
		b.WriteString("        String[] tcParts = new String[tcR.length];\n        for (int i = 0; i < tcR.length; i++) tcParts[i] = String.valueOf(tcR[i]);\n")
		b.WriteString("        System.out.println(formatArray(tcParts));\n")
	case signature.ReturnType.Array && signature.ReturnType.Base == "double":
		b.WriteString("        double[] tcR = " + call + ";\n")
		b.WriteString("        String[] tcParts = new String[tcR.length];\n        for (int i = 0; i < tcR.length; i++) tcParts[i] = String.format(java.util.Locale.ROOT, \"%.6f\", tcR[i]);\n")
		b.WriteString("        System.out.println(formatArray(tcParts));\n")
	case signature.ReturnType.Array && signature.ReturnType.Base == "bool":
		b.WriteString("        boolean[] tcR = " + call + ";\n")
		b.WriteString("        String[] tcParts = new String[tcR.length];\n        for (int i = 0; i < tcR.length; i++) tcParts[i] = String.valueOf(tcR[i]);\n")
		b.WriteString("        System.out.println(formatArray(tcParts));\n")
	case signature.ReturnType.Array:
		b.WriteString("        String[] tcR = " + call + ";\n")
		b.WriteString("        String[] tcParts = new String[tcR.length];\n        for (int i = 0; i < tcR.length; i++) tcParts[i] = \"\\\"\" + tcR[i] + \"\\\"\";\n")
		b.WriteString("        System.out.println(formatArray(tcParts));\n")
	case signature.ReturnType.Base == "string":
		b.WriteString("        System.out.println(\"\\\"\" + " + call + " + \"\\\"\");\n")
	case signature.ReturnType.Base == "double":
		b.WriteString("        System.out.println(String.format(java.util.Locale.ROOT, \"%.6f\", " + call + "));\n")
	case signature.ReturnType.Base == "bool":
		b.WriteString("        System.out.println(" + call + " ? \"true\" : \"false\");\n")
	default:
		b.WriteString("        System.out.println(" + call + ");\n")
	}
	b.WriteString("    }\n}\n")
	return b.String()
}

func tcJavaType(t tcType) string {
	switch {
	case t.Array && t.Base == "int":
		return "int[]"
	case t.Array && t.Base == "long":
		return "long[]"
	case t.Array && t.Base == "double":
		return "double[]"
	case t.Array && t.Base == "bool":
		return "boolean[]"
	case t.Array:
		return "String[]"
	case t.Base == "int":
		return "int"
	case t.Base == "long":
		return "long"
	case t.Base == "double":
		return "double"
	case t.Base == "bool":
		return "boolean"
	default:
		return "String"
	}
}

func tcJavaReadExpr(t tcType) string {
	switch {
	case t.Array && t.Base == "int":
		return "readIntArray()"
	case t.Array && t.Base == "long":
		return "readLongArray()"
	case t.Array && t.Base == "double":
		return "readDoubleArray()"
	case t.Array && t.Base == "bool":
		return "readBoolArray()"
	case t.Array:
		return "readStringArray()"
	case t.Base == "int":
		return "Integer.parseInt(readLine())"
	case t.Base == "long":
		return "Long.parseLong(readLine())"
	case t.Base == "double":
		return "Double.parseDouble(readLine())"
	case t.Base == "bool":
		return "readLine().equals(\"true\")"
	default:
		return "stripQuotes(readLine())"
	}
}

// tcPascalMain generates the Free Pascal driver program. The submission is a
// unit (TopCoder's Pascal function-unit convention) found in the same
// directory, so `uses` resolves it by unit name.
func tcPascalMain(unitName string, signature *tcSignature) string {
	var b strings.Builder
	b.WriteString("program tcmain;\n{$mode objfpc}{$H+}\nuses SysUtils, Classes, " + unitName + ";\n")
	// variable declarations
	vars := make([]string, 0, 8)
	for i, param := range signature.Params {
		vars = append(vars, "  p"+fmt.Sprint(i)+": "+tcPascalType(param.Type)+";")
	}
	vars = append(vars, "  line: AnsiString;", "  parts: TStringList;", "  i: Integer;")
	if signature.ReturnType.Array {
		vars = append(vars, "  j: Integer;")
	}
	vars = append(vars, "  result: "+tcPascalType(signature.ReturnType)+";")
	b.WriteString("var\n" + strings.Join(vars, "\n") + "\n")
	// helper for string arrays
	needsStringSplit := false
	for _, param := range signature.Params {
		if param.Type.Array && param.Type.Base == "string" {
			needsStringSplit = true
		}
	}
	if needsStringSplit {
		b.WriteString(`  function tcSplitStrings(const value: AnsiString): TStringArray;
  var
    cur: AnsiString;
    idx, start: Integer;
    inQuote: Boolean;
  begin
    SetLength(Result, 0);
    cur := '';
    inQuote := False;
    start := 1;
    for idx := 1 to Length(value) do
    begin
      if inQuote then
      begin
        cur := cur + value[idx];
        if value[idx] = '"' then inQuote := False;
      end
      else if value[idx] = '"' then
      begin
        cur := cur + value[idx];
        inQuote := True;
      end
      else if value[idx] = ',' then
      begin
        SetLength(Result, Length(Result) + 1);
        Result[High(Result)] := Trim(cur);
        cur := '';
      end
      else if (value[idx] <> '{') and (value[idx] <> '}') then
        cur := cur + value[idx];
    end;
    if cur <> '' then
    begin
      SetLength(Result, Length(Result) + 1);
      Result[High(Result)] := Trim(cur);
    end;
  end;

  function tcStripQuotes(const value: AnsiString): AnsiString;
  begin
    if (Length(value) >= 2) and (value[1] = '"') and (value[Length(value)] = '"') then
      Result := Copy(value, 2, Length(value) - 2)
    else
      Result := value;
  end;

`)
	}
	b.WriteString("begin\n")
	for i, param := range signature.Params {
		b.WriteString("  ReadLn(line);\n")
		b.WriteString(tcPascalReadExpr(param.Type, i))
	}
	callArgs := make([]string, len(signature.Params))
	for i := range signature.Params {
		callArgs[i] = "p" + fmt.Sprint(i)
	}
	call := signature.Method + "(" + strings.Join(callArgs, ", ") + ")"
	switch {
	case signature.ReturnType.Array && signature.ReturnType.Base == "string":
		b.WriteString("  result := " + call + ";\n")
		b.WriteString(`  write('{');
  for j := 0 to High(result) do
  begin
    if j > 0 then write(',');
    write('"', result[j], '"');
  end;
  writeln('}');
`)
	case signature.ReturnType.Array && signature.ReturnType.Base == "bool":
		b.WriteString("  result := " + call + ";\n")
		b.WriteString(`  write('{');
  for j := 0 to High(result) do
  begin
    if j > 0 then write(',');
    if result[j] then write('true') else write('false');
  end;
  writeln('}');
`)
	case signature.ReturnType.Array && signature.ReturnType.Base == "double":
		b.WriteString("  result := " + call + ";\n")
		b.WriteString(`  write('{');
  for j := 0 to High(result) do
  begin
    if j > 0 then write(',');
    write(result[j]:0:6);
  end;
  writeln('}');
`)
	case signature.ReturnType.Array:
		b.WriteString("  result := " + call + ";\n")
		b.WriteString(`  write('{');
  for j := 0 to High(result) do
  begin
    if j > 0 then write(',');
    write(result[j]);
  end;
  writeln('}');
`)
	case signature.ReturnType.Base == "string":
		b.WriteString("  write('\"');\n  write(" + call + ");\n  writeln('\"');\n")
	case signature.ReturnType.Base == "double":
		b.WriteString("  writeln(" + call + ":0:6);\n")
	case signature.ReturnType.Base == "bool":
		b.WriteString("  if " + call + " then writeln('true') else writeln('false');\n")
	default:
		b.WriteString("  writeln(" + call + ");\n")
	}
	b.WriteString("end.\n")
	return b.String()
}

func tcPascalType(t tcType) string {
	switch {
	case t.Array && t.Base == "int":
		return "array of LongInt"
	case t.Array && t.Base == "long":
		return "array of Int64"
	case t.Array && t.Base == "double":
		return "array of Double"
	case t.Array && t.Base == "bool":
		return "array of Boolean"
	case t.Array:
		return "TStringArray"
	case t.Base == "int":
		return "LongInt"
	case t.Base == "long":
		return "Int64"
	case t.Base == "double":
		return "Double"
	case t.Base == "bool":
		return "Boolean"
	default:
		return "AnsiString"
	}
}

func tcPascalReadExpr(t tcType, index int) string {
	name := "p" + fmt.Sprint(index)
	switch {
	case t.Array && t.Base == "string":
		return "  " + name + " := tcSplitStrings(Trim(line));\n"
	case t.Array:
		conv := map[string]string{"int": "StrToInt", "long": "StrToInt64", "double": "StrToFloat", "bool": ""}[t.Base]
		write := "StrToInt(Trim(parts[i]))"
		if conv == "StrToInt64" {
			write = "StrToInt64(Trim(parts[i]))"
		}
		if conv == "StrToFloat" {
			write = "StrToFloat(Trim(parts[i]))"
		}
		if conv == "" {
			write = "(Trim(parts[i]) = 'true')"
		}
		return fmt.Sprintf(`  line := Trim(line);
  parts := TStringList.Create;
  parts.StrictDelimiter := True;
  parts.Delimiter := ',';
  parts.QuoteChar := #0;
  parts.DelimitedText := Copy(line, 2, Length(line) - 2);
  SetLength(%s, parts.Count);
  for i := 0 to parts.Count - 1 do
    %s[i] := %s;
  parts.Free;
`, name, name, write)
	case t.Base == "int":
		return "  " + name + " := StrToInt(Trim(line));\n"
	case t.Base == "long":
		return "  " + name + " := StrToInt64(Trim(line));\n"
	case t.Base == "double":
		return "  " + name + " := StrToFloat(Trim(line));\n"
	case t.Base == "bool":
		return "  " + name + " := (Trim(line) = 'true');\n"
	default:
		return "  " + name + " := tcStripQuotes(Trim(line));\n"
	}
}
