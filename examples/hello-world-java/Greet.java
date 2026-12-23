import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** A Brokoli task: a public static method that takes rows and returns rows. */
public final class Greet {
    private Greet() {}

    /** The rows of the node before this one arrive as the "input" argument. */
    @SuppressWarnings("unchecked")
    public static List<Map<String, Object>> greet(Map<String, Object> arguments) {
        var rows = (List<Map<String, Object>>) arguments.get("input");
        return rows.stream().map(Greet::withGreeting).toList();
    }

    private static Map<String, Object> withGreeting(Map<String, Object> row) {
        var greeted = new LinkedHashMap<>(row);
        greeted.put("greeting", "Hello, " + row.get("name"));
        return greeted;
    }
}
